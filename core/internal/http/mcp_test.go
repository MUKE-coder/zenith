package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	zhttp "github.com/zenith/core/internal/http"
	"github.com/zenith/core/internal/storage"
)

// mcpClient speaks just enough JSON-RPC over Streamable HTTP to drive the
// endpoint the way a real client does.
//
// Written by hand rather than with an MCP client library: these tests are here
// to prove that what Zenith serves is what the protocol expects, and a client
// from the same module as the server would agree with it about any mistake they
// both made.
type mcpClient struct {
	srv *httptest.Server
	key string
	id  int

	// sessionID is what initialize handed back. The transport assigns one and
	// every later request must carry it, so a client that drops it gets a 400
	// -- which is exactly the mistake these tests should catch rather than
	// paper over.
	sessionID string
}

// mcpProtocolVersion is the revision these tests speak.
const mcpProtocolVersion = "2025-06-18"

func newMCPClient(h *harness) *mcpClient {
	return &mcpClient{srv: h.srv, key: testMCPKey}
}

// post sends one JSON-RPC message and returns the raw HTTP response.
func (c *mcpClient) post(t *testing.T, method string, params any) *http.Response {
	t.Helper()

	c.id++
	message := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.id,
		"method":  method,
	}
	if params != nil {
		message["params"] = params
	}

	body, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}

	req, err := http.NewRequest(http.MethodPost, c.srv.URL+zhttp.MCPPath, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", contentJSON)
	// A client must accept both, and a server may answer with either.
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.key != "" {
		req.Header.Set(authHeaderFn, "Bearer "+c.key)
	}
	if c.sessionID != "" {
		req.Header.Set(mcpSessionHeader, c.sessionID)
		req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	}

	resp, err := c.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s: %v", method, err)
	}
	return resp
}

// rpcResponse is a JSON-RPC reply. Result and Error are mutually exclusive.
type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// rpc sends a message and decodes a successful reply.
func (c *mcpClient) rpc(t *testing.T, method string, params any) json.RawMessage {
	t.Helper()

	resp := c.post(t, method, params)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: status %d, want 200: %s", method, resp.StatusCode, raw)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: read: %v", method, err)
	}

	var reply rpcResponse
	if err := json.Unmarshal(unwrapSSE(raw), &reply); err != nil {
		t.Fatalf("%s: decode %s: %v", method, raw, err)
	}
	if reply.Error != nil {
		t.Fatalf("%s: rpc error %d: %s", method, reply.Error.Code, reply.Error.Message)
	}
	return reply.Result
}

// unwrapSSE pulls the JSON out of an event-stream frame, so a test does not
// care which of the two shapes the transport chose.
func unwrapSSE(raw []byte) []byte {
	for line := range strings.SplitSeq(string(raw), "\n") {
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			return []byte(strings.TrimSpace(after))
		}
	}
	return raw
}

// mcpSessionHeader is the session id the transport assigns at initialize.
const mcpSessionHeader = "Mcp-Session-Id"

// initialize performs the handshake every session starts with, and keeps the
// session id for the calls that follow.
func (c *mcpClient) initialize(t *testing.T) {
	t.Helper()

	resp := c.post(t, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "zenith-test", "version": "0"},
	})
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("initialize: status %d, want 200: %s", resp.StatusCode, raw)
	}

	c.sessionID = resp.Header.Get(mcpSessionHeader)
	if c.sessionID == "" {
		t.Fatal("initialize returned no session id")
	}

	// The notification that says the client is ready. It carries no id and
	// expects no reply, which is why it is sent here rather than through rpc.
	c.notify(t, "notifications/initialized")
}

// notify sends a message with no id, which the protocol answers with 202 and
// no body.
func (c *mcpClient) notify(t *testing.T, method string) {
	t.Helper()

	body := []byte(`{"jsonrpc":"2.0","method":"` + method + `"}`)
	req, err := http.NewRequest(http.MethodPost, c.srv.URL+zhttp.MCPPath, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", contentJSON)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(authHeaderFn, "Bearer "+c.key)
	req.Header.Set(mcpSessionHeader, c.sessionID)
	req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)

	resp, err := c.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s: %v", method, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: status %d: %s", method, resp.StatusCode, raw)
	}
}

// toolResult is a tool's reply: content blocks, and whether it failed.
type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (r toolResult) text() string {
	parts := make([]string, 0, len(r.Content))
	for _, block := range r.Content {
		parts = append(parts, block.Text)
	}
	return strings.Join(parts, "\n")
}

// call invokes a tool and requires it to succeed.
func (c *mcpClient) call(t *testing.T, name string, args map[string]any) toolResult {
	t.Helper()

	result := c.callRaw(t, name, args)
	if result.IsError {
		t.Fatalf("%s failed: %s", name, result.text())
	}
	return result
}

// callRaw invokes a tool and returns whatever it answered, failure included.
func (c *mcpClient) callRaw(t *testing.T, name string, args map[string]any) toolResult {
	t.Helper()

	if args == nil {
		args = map[string]any{}
	}
	raw := c.rpc(t, "tools/call", map[string]any{"name": name, "arguments": args})

	var result toolResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("%s: decode result %s: %v", name, raw, err)
	}
	return result
}

// decode unmarshals a tool's JSON answer.
func decodeTool[T any](t *testing.T, result toolResult, into *T) {
	t.Helper()
	if err := json.Unmarshal([]byte(result.text()), into); err != nil {
		t.Fatalf("decode tool result %q: %v", result.text(), err)
	}
}

// ─── Authentication ──────────────────────────────────────────────────────────

// The endpoint hands out every client's secret api key. Nothing behind it may
// answer without the key.
func TestMCPRequiresTheKey(t *testing.T) {
	h := newHarness(t)

	tests := []struct {
		name string
		key  string
	}{
		{"no key at all", ""},
		{"a wrong key", "not-the-key-but-the-right-sort-of-length"},
		{"the key with a character changed", testMCPKey[:len(testMCPKey)-1] + "X"},
		{"a prefix of the key", testMCPKey[:10]},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &mcpClient{srv: h.srv, key: tc.key}

			resp := client.post(t, "tools/list", nil)
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", resp.StatusCode)
			}
		})
	}
}

// A developer's console token is not an MCP key. They authorize different
// things and must not be interchangeable.
func TestMCPRejectsASessionToken(t *testing.T) {
	h := newHarness(t)
	client := &mcpClient{srv: h.srv, key: h.login(t)}

	resp := client.post(t, "tools/list", nil)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", resp.StatusCode)
	}
}

// With no key configured the endpoint must not exist at all, rather than exist
// and let anyone in.
func TestMCPNotServedWithoutAKey(t *testing.T) {
	srv := httptest.NewServer(zhttp.New(zhttp.Deps{
		Events: nil, App: nil,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}).Routes())
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Post(srv.URL+zhttp.MCPPath, contentJSON,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404: an unconfigured deployment must serve no MCP endpoint",
			resp.StatusCode)
	}
}

// ─── Handshake and tool surface ──────────────────────────────────────────────

func TestMCPHandshakeAndToolList(t *testing.T) {
	h := newHarness(t)
	client := newMCPClient(h)
	client.initialize(t)

	raw := client.rpc(t, "tools/list", nil)

	var listed struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Properties map[string]any `json:"properties"`
			} `json:"inputSchema"`
			Annotations struct {
				ReadOnlyHint    *bool `json:"readOnlyHint"`
				DestructiveHint *bool `json:"destructiveHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}

	byName := map[string]bool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = true

		if tool.Description == "" {
			t.Errorf("%s has no description: a model cannot tell when to call it", tool.Name)
		}
		// Hints are what a client uses to decide what to confirm with a person,
		// so a tool with none is a tool it has to guess about.
		if tool.Annotations.ReadOnlyHint == nil {
			t.Errorf("%s declares no readOnlyHint", tool.Name)
		}
		if tool.Annotations.DestructiveHint == nil {
			t.Errorf("%s declares no destructiveHint", tool.Name)
		}
	}

	want := []string{
		"list_sites", "get_site", "get_site_credentials", "add_site", "update_site",
		"get_stats_summary", "get_traffic_timeseries", "get_top_pages",
		"get_breakdown", "get_custom_events", "get_realtime_visitors",
	}
	for _, name := range want {
		if !byName[name] {
			t.Errorf("tools/list is missing %s", name)
		}
	}

	// Nothing deletes. An agent holding this key must not be able to drop a
	// client's analytics, and the only guard that matters is the tool not
	// existing.
	for _, tool := range listed.Tools {
		if strings.Contains(tool.Name, "delete") || strings.Contains(tool.Name, "remove") {
			t.Errorf("%s deletes: the MCP surface is deliberately non-destructive", tool.Name)
		}
	}
}

// ─── Sites ───────────────────────────────────────────────────────────────────

func TestMCPListSites(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Count int `json:"count"`
		Sites []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Domain  string `json:"domain"`
			SiteKey string `json:"site_key"`
		} `json:"sites"`
	}
	decodeTool(t, client.call(t, "list_sites", nil), &out)

	if out.Count != 1 || len(out.Sites) != 1 {
		t.Fatalf("count = %d, sites = %d, want 1 and 1", out.Count, len(out.Sites))
	}
	if out.Sites[0].Domain != "example.com" || out.Sites[0].ID != "site-1" {
		t.Errorf("site = %+v, want site-1 / example.com", out.Sites[0])
	}
	if out.Sites[0].SiteKey != testSiteKey {
		t.Errorf("site_key = %q, want the public key", out.Sites[0].SiteKey)
	}
}

// Listing sites is a routine call. It must not spray every client's secret api
// key into the conversation that made it.
func TestMCPListSitesWithholdsTheSecretKey(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	body := client.call(t, "list_sites", nil).text()
	if strings.Contains(body, "zk_secret_api_key") {
		t.Errorf("list_sites returned a secret api key:\n%s", body)
	}
	if strings.Contains(body, "api_key") {
		t.Errorf("list_sites has an api_key field at all:\n%s", body)
	}
}

// Asking for the credentials is the one call that hands them over.
func TestMCPGetCredentials(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var creds struct {
		SiteID        string `json:"site_id"`
		BackendURL    string `json:"backend_url"`
		SiteKey       string `json:"site_key"`
		APIKey        string `json:"api_key"`
		Warning       string `json:"warning"`
		Env           string `json:"env"`
		ScriptSnippet string `json:"script_snippet"`
	}
	decodeTool(t, client.call(t, "get_site_credentials",
		map[string]any{"site": "example.com"}), &creds)

	if creds.SiteID != "site-1" {
		t.Errorf("site_id = %q, want site-1", creds.SiteID)
	}
	if creds.APIKey != "zk_secret_api_key" {
		t.Errorf("api_key = %q", creds.APIKey)
	}
	if creds.SiteKey != testSiteKey {
		t.Errorf("site_key = %q", creds.SiteKey)
	}
	if creds.Warning == "" {
		t.Error("no warning alongside the secret key")
	}

	// The backend URL is reconstructed from the request, because core does not
	// otherwise know what name it is reached by.
	if !strings.HasPrefix(creds.BackendURL, "http://127.0.0.1:") &&
		!strings.HasPrefix(creds.BackendURL, "http://localhost:") {
		t.Errorf("backend_url = %q, want the test server's own origin", creds.BackendURL)
	}

	// The snippet has to work as pasted. The attribute names are what the
	// tracker reads; a wrong one records nothing, silently.
	for _, want := range []string{
		`data-site-key="` + testSiteKey + `"`,
		creds.BackendURL + "/track.js",
		creds.BackendURL + "/api/collect",
	} {
		if !strings.Contains(creds.ScriptSnippet, want) {
			t.Errorf("snippet is missing %q:\n%s", want, creds.ScriptSnippet)
		}
	}

	// The secret must never be in the public half of the install.
	if strings.Contains(creds.ScriptSnippet, creds.APIKey) {
		t.Error("the tracking snippet contains the secret api key")
	}
	if !strings.Contains(creds.Env, "ZENITH_API_KEY=zk_secret_api_key") {
		t.Errorf("env block is missing the api key:\n%s", creds.Env)
	}
}

func TestMCPAddSite(t *testing.T) {
	h := newHarness(t)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Site struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Domain     string `json:"domain"`
			SiteKey    string `json:"site_key"`
			OwnerEmail string `json:"owner_email"`
		} `json:"site"`
		Credentials struct {
			SiteKey string `json:"site_key"`
			APIKey  string `json:"api_key"`
		} `json:"credentials"`
		NextSteps []string `json:"next_steps"`
	}
	decodeTool(t, client.call(t, "add_site", map[string]any{
		// A pasted URL, which is what someone actually has in hand.
		"name":        "Acme Corp",
		"domain":      "https://www.Acme.com/pricing",
		"owner_email": "owner@acme.com",
	}), &out)

	if out.Site.Domain != "acme.com" {
		t.Errorf("domain = %q, want acme.com: a pasted URL must be normalized",
			out.Site.Domain)
	}
	if out.Site.Name != "Acme Corp" || out.Site.OwnerEmail != "owner@acme.com" {
		t.Errorf("site = %+v", out.Site)
	}
	if out.Credentials.APIKey == "" || out.Credentials.SiteKey == "" {
		t.Fatalf("credentials = %+v, want both keys", out.Credentials)
	}
	if out.Credentials.SiteKey == out.Credentials.APIKey {
		t.Error("the public and secret keys are the same value")
	}
	if len(out.NextSteps) == 0 {
		t.Error("no next steps: adding a site is useless without installing it")
	}

	// It must really be there, readable by the rest of the product.
	stored, err := h.app.SiteByID(context.Background(), out.Site.ID)
	if err != nil {
		t.Fatalf("site not stored: %v", err)
	}
	if stored.Domain != "acme.com" {
		t.Errorf("stored domain = %q", stored.Domain)
	}
}

func TestMCPAddSiteRejectsBadInput(t *testing.T) {
	h := newHarness(t)
	client := newMCPClient(h)
	client.initialize(t)

	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			"no dot in the domain",
			map[string]any{"name": "Acme", "domain": "localhost"},
			"domain",
		},
		{
			"an empty name",
			map[string]any{"name": "   ", "domain": "acme.com"},
			"name",
		},
		{
			"something that is not an email",
			map[string]any{"name": "Acme", "domain": "acme.com", "owner_email": "nope"},
			"email",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := client.callRaw(t, "add_site", tc.args)
			if !result.IsError {
				t.Fatalf("accepted %v: %s", tc.args, result.text())
			}
			// The message is what the model reads to correct itself, so it has
			// to name the field it is about.
			if !strings.Contains(strings.ToLower(result.text()), tc.want) {
				t.Errorf("error %q does not mention %q", result.text(), tc.want)
			}
		})
	}
}

func TestMCPUpdateSite(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Name          string `json:"name"`
		Domain        string `json:"domain"`
		OwnerEmail    string `json:"owner_email"`
		DashboardPath string `json:"dashboard_path"`
		DashboardURL  string `json:"dashboard_url"`
	}
	decodeTool(t, client.call(t, "update_site", map[string]any{
		"site":           "site-1",
		"dashboard_path": "analytics-dashboard/",
	}), &out)

	if out.DashboardPath != "/analytics-dashboard" {
		t.Errorf("dashboard_path = %q, want /analytics-dashboard", out.DashboardPath)
	}
	if out.DashboardURL != "https://example.com/analytics-dashboard" {
		t.Errorf("dashboard_url = %q", out.DashboardURL)
	}
	// Untouched fields must survive a partial update.
	if out.Name != "Test Site" || out.Domain != "example.com" {
		t.Errorf("update changed a field it was not given: %+v", out)
	}
}

// An omitted argument means "leave it alone". Reading it as an empty string
// would switch a client's monthly report off by accident.
func TestMCPUpdateSiteLeavesOmittedFieldsAlone(t *testing.T) {
	h := newHarness(t)

	if err := h.app.CreateSite(context.Background(), storage.Site{
		ID: "site-2", Name: "Mailed", Domain: "mailed.com",
		SiteKey: "zk_pub_2", APIKey: "zk_sec_2", OwnerEmail: "owner@mailed.com",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	client := newMCPClient(h)
	client.initialize(t)

	client.call(t, "update_site", map[string]any{"site": "site-2", "name": "Renamed"})

	stored, err := h.app.SiteByID(context.Background(), "site-2")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if stored.OwnerEmail != "owner@mailed.com" {
		t.Errorf("owner_email = %q: renaming the site unsubscribed its owner", stored.OwnerEmail)
	}
	if stored.Name != "Renamed" {
		t.Errorf("name = %q, want Renamed", stored.Name)
	}
}

func TestMCPUpdateSiteNeedsAField(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	result := client.callRaw(t, "update_site", map[string]any{"site": "site-1"})
	if !result.IsError {
		t.Fatal("an update with no fields was accepted")
	}
}

// ─── Resolving a site ────────────────────────────────────────────────────────

// A site is named by id or by domain, because the caller has one or the other
// and never both.
func TestMCPResolvesSiteByIDOrDomain(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	for _, name := range []string{
		"site-1",
		"example.com",
		"www.example.com",
		"EXAMPLE.COM",
		"https://example.com/pricing",
	} {
		t.Run(name, func(t *testing.T) {
			var site struct {
				ID string `json:"id"`
			}
			decodeTool(t, client.call(t, "get_site", map[string]any{"site": name}), &site)

			if site.ID != "site-1" {
				t.Errorf("%q resolved to %q, want site-1", name, site.ID)
			}
		})
	}
}

// An unknown site is the caller's mistake to fix, so it comes back as a tool
// error with a way forward -- not as a protocol failure the model cannot see.
func TestMCPUnknownSiteIsARecoverableError(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	result := client.callRaw(t, "get_stats_summary", map[string]any{"site": "nope.example"})
	if !result.IsError {
		t.Fatalf("unknown site was accepted: %s", result.text())
	}
	if !strings.Contains(result.text(), "list_sites") {
		t.Errorf("error %q does not say how to recover", result.text())
	}
}

// ─── Analytics ───────────────────────────────────────────────────────────────

// seedMCPTraffic records pageviews through ingestion, so the stats tools read
// them at the times a real visit would produce. The stats tests write to the
// store directly instead, because they pin a date; these need "now".
func seedMCPTraffic(t *testing.T, h *harness) {
	t.Helper()

	for _, path := range []string{"/", "/", "/pricing"} {
		resp := h.postUA(t, "/api/collect",
			`{"site_key":"`+testSiteKey+`","url":"https://example.com`+path+`",`+
				`"referrer":"https://news.ycombinator.com/"}`, browserUA)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("seed pageview %s: status %d", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestMCPStatsSummary(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)
	seedMCPTraffic(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Site struct {
			Domain string `json:"domain"`
		} `json:"site"`
		Period struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"period"`
		Summary struct {
			Visitors  int64 `json:"unique_visitors"`
			Pageviews int64 `json:"pageviews"`
			Sessions  int64 `json:"sessions"`
		} `json:"summary"`
	}
	decodeTool(t, client.call(t, "get_stats_summary",
		map[string]any{"site": "example.com"}), &out)

	if out.Summary.Pageviews != 3 {
		t.Errorf("pageviews = %d, want 3", out.Summary.Pageviews)
	}
	// One browser, one address: three views by one visitor in one session.
	if out.Summary.Visitors != 1 || out.Summary.Sessions != 1 {
		t.Errorf("visitors = %d, sessions = %d, want 1 and 1",
			out.Summary.Visitors, out.Summary.Sessions)
	}
	if out.Site.Domain != "example.com" {
		t.Errorf("site.domain = %q: a result must name the site it is about", out.Site.Domain)
	}
	// The period is echoed so a model never has to assume what "the last 30
	// days" resolved to.
	if out.Period.From == "" || out.Period.To == "" {
		t.Errorf("period = %+v, want both bounds", out.Period)
	}
}

func TestMCPStatsSummaryComparesPeriods(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)
	seedMCPTraffic(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Previous *struct {
			Pageviews int64 `json:"pageviews"`
		} `json:"previous_period"`
		Change *struct {
			Pageviews *float64 `json:"pageviews"`
		} `json:"change_percent"`
	}
	decodeTool(t, client.call(t, "get_stats_summary",
		map[string]any{"site": "example.com", "compare": true}), &out)

	if out.Previous == nil || out.Change == nil {
		t.Fatalf("compare returned no comparison: %+v", out)
	}
	if out.Previous.Pageviews != 0 {
		t.Errorf("previous pageviews = %d, want 0", out.Previous.Pageviews)
	}
	// Growth from nothing has no percentage, and saying 0 or 100 would both be
	// a lie. Null is the honest answer.
	if out.Change.Pageviews != nil {
		t.Errorf("change = %v, want null when the previous period was empty",
			*out.Change.Pageviews)
	}
}

func TestMCPTopPagesAndBreakdown(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)
	seedMCPTraffic(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	t.Run("top pages", func(t *testing.T) {
		var out struct {
			TopPages []struct {
				Label     string `json:"label"`
				Pageviews int64  `json:"pageviews"`
			} `json:"top_pages"`
			EntryPages []struct {
				Label string `json:"label"`
			} `json:"entry_pages"`
		}
		decodeTool(t, client.call(t, "get_top_pages",
			map[string]any{"site": "example.com"}), &out)

		if len(out.TopPages) == 0 {
			t.Fatal("no pages")
		}
		if out.TopPages[0].Label != "/" || out.TopPages[0].Pageviews != 2 {
			t.Errorf("busiest page = %+v, want / with 2 views", out.TopPages[0])
		}
		if len(out.EntryPages) == 0 {
			t.Error("no entry pages")
		}
	})

	t.Run("referrer breakdown", func(t *testing.T) {
		var out struct {
			Dimension string `json:"dimension"`
			Rows      []struct {
				Label string `json:"label"`
			} `json:"rows"`
		}
		decodeTool(t, client.call(t, "get_breakdown",
			map[string]any{"site": "example.com", "dimension": "referrer"}), &out)

		if out.Dimension != "referrer" {
			t.Errorf("dimension = %q", out.Dimension)
		}
		if len(out.Rows) != 1 || out.Rows[0].Label != "news.ycombinator.com" {
			t.Errorf("rows = %+v, want news.ycombinator.com", out.Rows)
		}
	})

	// A dimension becomes a column name in the SQL, so only the whitelist may
	// ever reach the store.
	t.Run("an invented dimension", func(t *testing.T) {
		result := client.callRaw(t, "get_breakdown",
			map[string]any{"site": "example.com", "dimension": "visitor_hash"})
		if !result.IsError {
			t.Fatalf("accepted an unknown dimension: %s", result.text())
		}
	})
}

func TestMCPRealtimeVisitors(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)
	seedMCPTraffic(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Visitors      int64 `json:"visitors_now"`
		WindowMinutes int   `json:"window_minutes"`
	}
	decodeTool(t, client.call(t, "get_realtime_visitors",
		map[string]any{"site": "example.com"}), &out)

	if out.Visitors != 1 {
		t.Errorf("visitors_now = %d, want 1", out.Visitors)
	}
	// The window has to come back with the number, or it is uninterpretable.
	if out.WindowMinutes != int(storage.RealtimeWindow.Minutes()) {
		t.Errorf("window_minutes = %d", out.WindowMinutes)
	}
}

func TestMCPTimeseries(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)
	seedMCPTraffic(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Granularity string `json:"granularity"`
		Buckets     []struct {
			Date      string `json:"date"`
			Pageviews int64  `json:"pageviews"`
		} `json:"buckets"`
	}
	decodeTool(t, client.call(t, "get_traffic_timeseries",
		map[string]any{"site": "example.com", "from": "2020-01-01", "to": "2020-01-07",
			"granularity": "day"}), &out)

	if out.Granularity != "day" {
		t.Errorf("granularity = %q", out.Granularity)
	}
	// Empty buckets are included as zeroes, so a gap reads as a gap.
	if len(out.Buckets) != 7 {
		t.Errorf("buckets = %d, want 7", len(out.Buckets))
	}
}

// An hourly year is 8,760 points: the whole table, not an answer. Refused
// rather than truncated, because a shortened series looks like a site that
// stopped getting traffic.
func TestMCPTimeseriesRefusesTooManyBuckets(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	result := client.callRaw(t, "get_traffic_timeseries", map[string]any{
		"site": "example.com", "from": "2020-01-01", "to": "2020-12-31",
		"granularity": "hour",
	})
	if !result.IsError {
		t.Fatalf("a year of hourly buckets was accepted")
	}
	if !strings.Contains(result.text(), "coarser") {
		t.Errorf("error %q does not say how to narrow the request", result.text())
	}
}

func TestMCPCustomEvents(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	resp := h.postUA(t, "/api/collect",
		`{"site_key":"`+testSiteKey+`","url":"https://example.com/pricing",`+
			`"name":"signup","props":{"plan":"pro"}}`, browserUA)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("seed event: status %d", resp.StatusCode)
	}
	resp.Body.Close()

	client := newMCPClient(h)
	client.initialize(t)

	var out struct {
		Events []struct {
			Name  string `json:"name"`
			Count int64  `json:"count"`
		} `json:"events"`
		Props []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"properties"`
	}
	decodeTool(t, client.call(t, "get_custom_events",
		map[string]any{"site": "example.com", "event_name": "signup"}), &out)

	if len(out.Events) != 1 || out.Events[0].Name != "signup" {
		t.Fatalf("events = %+v, want one signup", out.Events)
	}
	if len(out.Props) != 1 || out.Props[0].Key != "plan" || out.Props[0].Value != "pro" {
		t.Errorf("properties = %+v, want plan=pro", out.Props)
	}
}

// A range has to be given as a pair. Half of one is a mistake, not a default.
func TestMCPRejectsAHalfRange(t *testing.T) {
	h := newHarness(t)
	seedSite(t, h)

	client := newMCPClient(h)
	client.initialize(t)

	result := client.callRaw(t, "get_stats_summary",
		map[string]any{"site": "example.com", "from": "2026-01-01"})
	if !result.IsError {
		t.Fatalf("a from with no to was accepted: %s", result.text())
	}
}
