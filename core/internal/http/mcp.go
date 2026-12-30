package http

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/zenith/core/internal/storage"
)

// MCPPath is where the MCP endpoint answers. A client points at
// https://<your-zenith>/mcp.
const MCPPath = "/mcp"

// MCPKeyHeader carries the MCP key for clients that cannot set an
// Authorization header. Authorization: Bearer <key> is the normal way.
const MCPKeyHeader = "X-Zenith-MCP-Key"

// mcpName and mcpVersion identify this server to a client. The version is the
// tool surface's, not core's: it is what a client caches capabilities against.
const (
	mcpName    = "zenith-analytics"
	mcpVersion = "1.0.0"
)

// mcpRowLimit is how many rows a breakdown tool returns by default.
//
// Far smaller than the dashboard's 50, because the consumer is different: a
// panel can scroll, a model's context cannot. Ten rows answer "what are the top
// pages", and a caller that genuinely wants the long tail can ask for it.
const mcpRowLimit = 10

// mcpMaxBuckets caps a timeseries. An hourly year is 8,760 points, which is
// not an answer to any question a person asked -- it is the whole table, and it
// would crowd out everything else in the conversation it was fetched for.
const mcpMaxBuckets = 400

// mcpTimeout caps one tool call's work.
//
// Shorter than the router's 30s so a slow aggregation fails as a tool error the
// model can read and narrow, rather than as a dead connection it cannot.
const mcpTimeout = 20 * time.Second

// mcpInstructions tell a client what this server is for. They are read once, at
// connect, and they are the only chance to explain the two keys -- the
// distinction the whole security model rests on and the one an agent is most
// likely to get backwards.
const mcpInstructions = `Zenith is a privacy-first, self-hosted web analytics service. One deployment
tracks many client websites, and this server manages them.

A site has two keys and they are not interchangeable. The site key is public:
it ships inside the tracking snippet on every page and only authorizes writing
events. The api key is secret: it reads that site's analytics and must stay
server-side -- never paste it into client-side code, a public repository, or a
page a visitor loads.

Resolve a site by its id or by its domain; both work wherever a tool takes
"site". Dates are UTC, ranges are half-open, and a bare date in "to" covers
that whole day. When no range is given, tools report the last 30 days.`

// mountMCP registers the MCP endpoint on r.
//
// The whole endpoint sits behind one key that grants what a developer's session
// grants: every site, every number, and every secret api key. That is the point
// -- the caller is the developer's own agent -- but it is also why there is no
// unauthenticated mode and why the key never appears in a URL.
func (s *Server) mountMCP(r chi.Router) {
	handler := mcpserver.NewStreamableHTTPServer(s.mcpServer(),
		// Streaming off. A GET listening stream would sit open indefinitely,
		// and the router's 30s timeout would cut it every half minute, leaving
		// a client reconnecting forever. Tools answer on their POST, which is
		// all a tools-only server has to say.
		mcpserver.WithDisableStreaming(true),
		mcpserver.WithStreamableHTTPLogger(s.log),
	)

	r.Use(s.requireMCPKey)

	// Both forms: chi mounts a subrouter at the pattern and at pattern/*, and
	// a client configured with a trailing slash must not get a 404 for it.
	r.Handle("/", handler)
	r.Handle("/*", handler)
}

// mcpServer builds the tool surface.
func (s *Server) mcpServer() *mcpserver.MCPServer {
	srv := mcpserver.NewMCPServer(mcpName, mcpVersion,
		mcpserver.WithInstructions(mcpInstructions),
		mcpserver.WithToolCapabilities(false),
		// A panic in a tool handler must not take down the process that is
		// also ingesting every site's traffic.
		mcpserver.WithRecovery(),
		// Reject arguments that do not match the declared schema here, so no
		// handler has to re-derive what a missing field means.
		mcpserver.WithInputSchemaValidation(),
		mcpserver.WithLogger(s.log),
	)

	s.registerSiteTools(srv)
	s.registerStatsTools(srv)
	return srv
}

// readOnly marks a tool that only reads. Clients use these hints to decide what
// to confirm with a person first, so they are worth stating accurately.
func readOnly() []mcp.ToolOption {
	return []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		// Everything here is answered from this deployment's own stores.
		mcp.WithOpenWorldHintAnnotation(false),
	}
}

// writes marks a tool that changes something.
func writes(idempotent bool) []mcp.ToolOption {
	return []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(false),
		// Nothing here deletes. Adding a site and editing its name are both
		// reversible, which is the distinction this hint exists to draw.
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(idempotent),
		mcp.WithOpenWorldHintAnnotation(false),
	}
}

// tool builds a tool definition: a description, a set of annotations, and its
// parameters.
func tool(name, description string, annotations []mcp.ToolOption, params ...mcp.ToolOption) mcp.Tool {
	opts := make([]mcp.ToolOption, 0, len(annotations)+len(params)+1)
	opts = append(opts, mcp.WithDescription(description))
	opts = append(opts, annotations...)
	opts = append(opts, params...)
	return mcp.NewTool(name, opts...)
}

// siteParam is the argument every per-site tool takes.
func siteParam() mcp.ToolOption {
	return mcp.WithString("site",
		mcp.Required(),
		mcp.Description("Site id or domain, e.g. \"example.com\". List sites first if unsure."))
}

// rangeParams are the optional date bounds. Both or neither.
func rangeParams() []mcp.ToolOption {
	return []mcp.ToolOption{
		mcp.WithString("from",
			mcp.Description("Start date, inclusive: YYYY-MM-DD or RFC3339. "+
				"Omit both from and to for the last 30 days.")),
		mcp.WithString("to",
			mcp.Description("End date: YYYY-MM-DD covers that whole day. "+
				"Required if from is given.")),
	}
}

func limitParam() mcp.ToolOption {
	return mcp.WithNumber("limit",
		mcp.Min(1), mcp.Max(maxBreakdownLimit),
		mcp.Description(fmt.Sprintf("Rows to return, 1-%d. Default %d.",
			maxBreakdownLimit, mcpRowLimit)))
}

// ─── Authentication ──────────────────────────────────────────────────────────

type mcpCtxKey int

const originKey mcpCtxKey = iota

// requireMCPKey rejects any MCP request that does not carry the key.
//
// In front of the whole endpoint rather than inside each tool: initialize and
// tools/list are not tool calls, and a per-tool check would publish the shape
// of a deployment's analytics surface to anyone who asked.
func (s *Server) requireMCPKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := bearerToken(r)
		if !ok {
			key = strings.TrimSpace(r.Header.Get(MCPKeyHeader))
		}

		// Constant time: the key is a fixed secret compared on every request,
		// which is exactly the shape a timing attack needs.
		if subtle.ConstantTimeCompare([]byte(key), []byte(s.mcpKey)) != 1 {
			s.log.Warn("mcp: rejected", "remote", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", `Bearer realm="zenith-mcp"`)
			writeError(w, http.StatusUnauthorized,
				"Set Authorization: Bearer <ZENITH_MCP_KEY>.")
			return
		}

		next.ServeHTTP(w, r.WithContext(
			context.WithValue(r.Context(), originKey, publicOrigin(r))))
	})
}

// publicOrigin reconstructs the URL clients reach this deployment at.
//
// The install snippet and the client's config both have to name the backend,
// and the only thing that knows the public hostname is the request: core
// listens on a container port behind a reverse proxy and is never told what
// name was used to reach it.
func publicOrigin(r *http.Request) string {
	host := r.Host
	if forwarded := firstValue(r.Header.Get("X-Forwarded-Host")); forwarded != "" {
		host = forwarded
	}

	scheme := "http"
	switch {
	case r.TLS != nil:
		scheme = "https"
	case firstValue(r.Header.Get("X-Forwarded-Proto")) != "":
		scheme = strings.ToLower(firstValue(r.Header.Get("X-Forwarded-Proto")))
	case !isLoopbackHost(host):
		// Reached by name over plain HTTP: a proxy that terminated TLS and
		// forgot the header. Naming http:// on a public domain would put a
		// mixed-content snippet in the client's pages, which fails silently in
		// every browser -- so assume the proxy, not the scheme we were handed.
		scheme = "https"
	}

	return scheme + "://" + host
}

// firstValue takes the first entry of a comma-joined header, which is what a
// chain of proxies appending to X-Forwarded-* produces.
func firstValue(header string) string {
	first, _, _ := strings.Cut(header, ",")
	return strings.TrimSpace(first)
}

func isLoopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// originFrom returns the deployment's public URL, as the request that is being
// served reported it.
func originFrom(ctx context.Context) string {
	origin, _ := ctx.Value(originKey).(string)
	return origin
}

// ─── Results ─────────────────────────────────────────────────────────────────

// mcpJSON renders a tool's answer.
//
// Indented, because a model reads this, and as text rather than structured
// content, which a tool that declares no output schema should not be sending.
func mcpJSON(v any) (*mcp.CallToolResult, error) {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		// Unreachable: nothing below encodes a channel or a func. Said out
		// loud anyway, because an empty result that looked like an answer
		// would be the worst possible failure here.
		return mcp.NewToolResultError("Couldn't encode that result: " + err.Error()), nil
	}
	return mcp.NewToolResultText(string(body)), nil
}

// mcpFail reports a failure the caller can do something about.
//
// It is a result, not a Go error: a protocol-level error is the client's
// problem to handle, while a tool result reaches the model, which can read
// "no such site" and list the sites instead of giving up.
func mcpFail(format string, a ...any) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultErrorf(format, a...), nil
}

// mcpBroke reports a failure the caller cannot. The detail goes to the log,
// where it belongs, and the caller is told what did not happen.
func (s *Server) mcpBroke(what string, err error) (*mcp.CallToolResult, error) {
	s.log.Error("mcp: "+what, "err", err)
	return mcpFail("Couldn't %s. The server logged why; try again.", what)
}

// ─── Shared argument handling ────────────────────────────────────────────────

// mcpSite resolves the site a tool was asked about, by id or by domain.
//
// By either, because the two callers name sites differently: a tool that just
// listed the sites has ids, and a person asking their agent about a client has
// a domain. Requiring the id would mean every question cost two calls.
func (s *Server) mcpSite(ctx context.Context, raw string) (storage.Site, error) {
	wanted := strings.TrimSpace(raw)
	if wanted == "" {
		return storage.Site{}, badInput("Name a site by its id or domain.")
	}

	site, err := s.app.SiteByID(ctx, wanted)
	if err == nil {
		return site, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return storage.Site{}, err
	}

	// Not an id. Try it as a domain, normalized the same way a stored domain
	// was, so "https://www.Example.com/" finds example.com.
	domain, domainErr := normalizeDomain(wanted)
	if domainErr != nil {
		return storage.Site{}, badInput(fmt.Sprintf(
			"No site with id %q, and it is not a domain either.", wanted))
	}

	sites, err := s.app.ListSites(ctx)
	if err != nil {
		return storage.Site{}, err
	}
	for _, candidate := range sites {
		if candidate.Domain == domain {
			return candidate, nil
		}
	}

	return storage.Site{}, badInput(fmt.Sprintf(
		"No site for %q. Call list_sites to see which sites exist.", domain))
}

// mcpQuery resolves the site and period a stats tool was asked for.
func (s *Server) mcpQuery(
	ctx context.Context, req mcp.CallToolRequest,
) (storage.Query, storage.Site, error) {
	site, err := s.mcpSite(ctx, req.GetString("site", ""))
	if err != nil {
		return storage.Query{}, storage.Site{}, err
	}

	from, to, err := resolveRange(req.GetString("from", ""), req.GetString("to", ""))
	if err != nil {
		return storage.Query{}, storage.Site{}, badInput(err.Error())
	}

	limit := req.GetInt("limit", mcpRowLimit)
	if limit < 1 || limit > maxBreakdownLimit {
		return storage.Query{}, storage.Site{}, badInput(fmt.Sprintf(
			"limit must be between 1 and %d.", maxBreakdownLimit))
	}

	return storage.Query{
		SiteID: site.ID,
		From:   from,
		To:     to,
		Limit:  limit,
		// Internal navigation sets a referrer, so without this a site's top
		// referrer is always itself.
		ExcludeReferrer: strings.TrimPrefix(site.Domain, "www."),
	}, site, nil
}

// withTimeout bounds one tool call.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, mcpTimeout)
}

// periodJSON echoes the range a result covers, so a model never has to assume
// which dates "last 30 days" resolved to.
type periodJSON struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func toPeriodJSON(q storage.Query) periodJSON {
	return periodJSON{
		From: q.From.Format(time.RFC3339),
		To:   q.To.Format(time.RFC3339),
	}
}
