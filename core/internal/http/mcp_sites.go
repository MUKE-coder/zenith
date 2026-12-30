package http

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/zenith/core/internal/storage"
)

// registerSiteTools adds the tools that manage sites.
func (s *Server) registerSiteTools(srv *mcpserver.MCPServer) {
	srv.AddTool(tool("list_sites",
		"List every website tracked by this Zenith deployment, with each site's "+
			"id, domain and public site key. Start here: the ids and domains it "+
			"returns are what every other tool takes as \"site\". Secret api keys "+
			"are not included -- use get_site_credentials for one site's keys.",
		readOnly()), s.mcpListSites)

	srv.AddTool(tool("get_site",
		"Get one site's details by id or domain: name, domain, public site key, "+
			"owner email, and where the client's dashboard is mounted.",
		readOnly(), siteParam()), s.mcpGetSite)

	srv.AddTool(tool("get_site_credentials",
		"Get one site's keys and ready-to-paste install configuration: the backend "+
			"URL, the public site key, the SECRET api key, the environment "+
			"variables, and the tracking snippet. The api key reads this client's "+
			"analytics -- keep it server-side, never in client code or a public "+
			"repository.",
		readOnly(), siteParam()), s.mcpGetCredentials)

	srv.AddTool(tool("add_site",
		"Add a website to track. Zenith generates the site's two keys, and the "+
			"result includes everything needed to install tracking in the client's "+
			"project. The domain is normalized to a bare hostname, so a pasted URL "+
			"is fine.",
		writes(false),
		mcp.WithString("name",
			mcp.Required(), mcp.MaxLength(maxSiteName),
			mcp.Description("What to call the site, e.g. \"Acme Corp\".")),
		mcp.WithString("domain",
			mcp.Required(), mcp.MaxLength(maxSiteDomain),
			mcp.Description("The site's domain, e.g. \"acme.com\".")),
		mcp.WithString("owner_email",
			mcp.Description("The client who receives the monthly report. "+
				"Omit for no report.")),
	), s.mcpAddSite)

	srv.AddTool(tool("update_site",
		"Change a site's name, domain, owner email, or dashboard path. Only the "+
			"fields given are changed. Keys cannot be rotated here: that would "+
			"invalidate every installed snippet.",
		writes(true),
		siteParam(),
		mcp.WithString("name",
			mcp.MaxLength(maxSiteName), mcp.Description("New display name.")),
		mcp.WithString("domain",
			mcp.MaxLength(maxSiteDomain), mcp.Description("New domain.")),
		mcp.WithString("owner_email",
			mcp.Description("Who receives the monthly report. "+
				"An empty string turns the report off.")),
		mcp.WithString("dashboard_path",
			mcp.MaxLength(maxDashboardPath),
			mcp.Description("Where the client mounted their dashboard, e.g. "+
				"\"/analytics-dashboard\". Used for the report email's link.")),
	), s.mcpUpdateSite)
}

// siteBriefJSON is a site as the read tools report it.
//
// Deliberately not siteJSON: that one carries the secret api key, because its
// only caller is the developer's own console. Handing an agent every client's
// api key on a routine list is a different thing entirely, so the key has its
// own tool and a description that says what it is.
type siteBriefJSON struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`

	// SiteKey is public: it ships in the snippet on every page.
	SiteKey string `json:"site_key"`

	OwnerEmail    string `json:"owner_email,omitempty"`
	DashboardPath string `json:"dashboard_path,omitempty"`
	DashboardURL  string `json:"dashboard_url,omitempty"`
	CreatedAt     string `json:"created_at"`
}

func toSiteBriefJSON(site storage.Site) siteBriefJSON {
	return siteBriefJSON{
		ID:            site.ID,
		Name:          site.Name,
		Domain:        site.Domain,
		SiteKey:       site.SiteKey,
		OwnerEmail:    site.OwnerEmail,
		DashboardPath: site.DashboardPath,
		DashboardURL:  site.DashboardURL(),
		CreatedAt:     site.CreatedAt.UTC().Format("2006-01-02"),
	}
}

func (s *Server) mcpListSites(
	ctx context.Context, _ mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	sites, err := s.app.ListSites(ctx)
	if err != nil {
		return s.mcpBroke("list sites", err)
	}

	out := struct {
		Count int             `json:"count"`
		Sites []siteBriefJSON `json:"sites"`
	}{Count: len(sites), Sites: make([]siteBriefJSON, 0, len(sites))}

	for _, site := range sites {
		out.Sites = append(out.Sites, toSiteBriefJSON(site))
	}
	return mcpJSON(out)
}

func (s *Server) mcpGetSite(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	site, err := s.mcpSite(ctx, req.GetString("site", ""))
	if err != nil {
		return s.mcpSiteError(err)
	}
	return mcpJSON(toSiteBriefJSON(site))
}

// credentialsJSON is everything needed to install Zenith in a client's project.
//
// The install text is assembled here rather than left to the model, because a
// snippet an agent wrote from memory is a snippet that silently records
// nothing: one wrong attribute name and the tracker returns without sending.
type credentialsJSON struct {
	SiteID string `json:"site_id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`

	BackendURL string `json:"backend_url"`

	// SiteKey is public, APIKey is secret. The warning rides along with them,
	// because this object may be read far from the tool description that
	// explained the difference.
	SiteKey string `json:"site_key"`
	APIKey  string `json:"api_key"`
	Warning string `json:"warning"`

	Env            string `json:"env"`
	ScriptSnippet  string `json:"script_snippet"`
	PackageInstall string `json:"package_install"`
	DashboardURL   string `json:"dashboard_url,omitempty"`
}

func (s *Server) mcpGetCredentials(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	site, err := s.mcpSite(ctx, req.GetString("site", ""))
	if err != nil {
		return s.mcpSiteError(err)
	}

	s.log.Info("mcp: credentials read", "site_id", site.ID)
	return mcpJSON(credentialsOf(site, originFrom(ctx)))
}

func credentialsOf(site storage.Site, backend string) credentialsJSON {
	return credentialsJSON{
		SiteID:     site.ID,
		Name:       site.Name,
		Domain:     site.Domain,
		BackendURL: backend,
		SiteKey:    site.SiteKey,
		APIKey:     site.APIKey,
		Warning: "site_key is public and ships in the tracking snippet. " +
			"api_key is SECRET: it reads this site's analytics. Put it in the " +
			"server environment only -- never in client-side code, a committed " +
			"file, or anything a visitor's browser loads.",
		Env: fmt.Sprintf(
			"ZENITH_URL=%s\nZENITH_SITE_KEY=%s\nZENITH_API_KEY=%s",
			backend, site.SiteKey, site.APIKey),
		ScriptSnippet: fmt.Sprintf(
			"<script\n  src=\"%s/track.js\"\n  data-site-key=\"%s\"\n"+
				"  data-endpoint=\"%s/api/collect\"\n  defer\n></script>",
			backend, site.SiteKey, backend),
		PackageInstall: "pnpm add zenith-analytics\n" +
			"npx zenith init      # config/zenith.ts + the dashboard route\n" +
			"npx zenith hash      # a password for the client's dashboard",
		DashboardURL: site.DashboardURL(),
	}
}

func (s *Server) mcpAddSite(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	site, err := s.createSite(ctx, createSiteRequest{
		Name:       req.GetString("name", ""),
		Domain:     req.GetString("domain", ""),
		OwnerEmail: req.GetString("owner_email", ""),
	})
	switch {
	case errors.As(err, new(invalidInput)):
		return mcpFail("%s", err.Error())
	case errors.Is(err, storage.ErrConflict):
		return mcpFail("That site already exists.")
	case err != nil:
		return s.mcpBroke("add that site", err)
	}

	// The credentials come back with the site because they are the reason
	// anyone adds one, and because asking for them separately would mean a
	// second call that hands out a secret -- one more place for it to be
	// logged.
	return mcpJSON(struct {
		Site        siteBriefJSON   `json:"site"`
		Credentials credentialsJSON `json:"credentials"`
		NextSteps   []string        `json:"next_steps"`
	}{
		Site:        toSiteBriefJSON(site),
		Credentials: credentialsOf(site, originFrom(ctx)),
		NextSteps: []string{
			"Put the env values in the client project's server environment.",
			"Install tracking: either the package, or the script snippet in <head>.",
			"For a prerendered Next.js build, ZENITH_SITE_KEY must be set at " +
				"build time as well as run time, or the snippet is baked out of " +
				"every page and nothing is recorded.",
			"Record where the dashboard is mounted with update_site " +
				"(dashboard_path), so the monthly report can link to it.",
		},
	})
}

func (s *Server) mcpUpdateSite(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	site, err := s.mcpSite(ctx, req.GetString("site", ""))
	if err != nil {
		return s.mcpSiteError(err)
	}

	// Only the fields the caller actually sent. A tool argument that was
	// omitted must not read as "set this to empty": that is the difference
	// between leaving the monthly report alone and switching it off.
	args := req.GetArguments()
	var update updateSiteRequest
	for _, field := range []struct {
		name string
		into **string
	}{
		{"name", &update.Name},
		{"domain", &update.Domain},
		{"owner_email", &update.OwnerEmail},
		{"dashboard_path", &update.DashboardPath},
	} {
		raw, present := args[field.name]
		if !present {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return mcpFail("%s must be a string.", field.name)
		}
		*field.into = &value
	}

	if update.Name == nil && update.Domain == nil &&
		update.OwnerEmail == nil && update.DashboardPath == nil {
		return mcpFail("Give at least one field to change.")
	}

	updated, err := s.updateSite(ctx, site, update)
	switch {
	case errors.As(err, new(invalidInput)):
		return mcpFail("%s", err.Error())
	case errors.Is(err, storage.ErrNotFound):
		return mcpFail("No such site.")
	case err != nil:
		return s.mcpBroke("save that site", err)
	}

	return mcpJSON(toSiteBriefJSON(updated))
}

// mcpSiteError reports a failed site lookup.
//
// A rejected name is the caller's to fix and says so; anything else is the
// deployment's and is logged instead.
func (s *Server) mcpSiteError(err error) (*mcp.CallToolResult, error) {
	if errors.As(err, new(invalidInput)) {
		return mcpFail("%s", err.Error())
	}
	return s.mcpBroke("look up that site", err)
}
