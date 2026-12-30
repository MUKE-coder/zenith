package http

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/zenith/core/internal/storage"
)

// mcpDimensions are the breakdowns get_breakdown offers, in the order the
// description lists them.
var mcpDimensions = []storage.Dimension{
	storage.DimCountry, storage.DimDevice, storage.DimBrowser, storage.DimOS,
	storage.DimReferrer, storage.DimPath,
	storage.DimUTMSource, storage.DimUTMMedium, storage.DimUTMCampaign,
	storage.DimUTMTerm, storage.DimUTMContent,
}

// registerStatsTools adds the tools that read analytics.
func (s *Server) registerStatsTools(srv *mcpserver.MCPServer) {
	srv.AddTool(tool("get_stats_summary",
		"Headline analytics for a site and period: unique visitors, pageviews, "+
			"sessions, pages per visit, bounce rate and average visit duration. "+
			"Set compare to true to get the previous equal-length period "+
			"alongside, with the percent change. This is the right first call for "+
			"\"how is this site doing\".",
		readOnly(),
		append([]mcp.ToolOption{
			siteParam(),
			mcp.WithBoolean("compare",
				mcp.Description("Also return the previous equal-length period "+
					"and the percent change. Default false.")),
		}, rangeParams()...)...), s.mcpSummary)

	srv.AddTool(tool("get_traffic_timeseries",
		"Traffic over time as buckets of visitors and pageviews, for charting or "+
			"for spotting a spike or a drop. Granularity defaults to a bucket size "+
			"that suits the range.",
		readOnly(),
		append([]mcp.ToolOption{
			siteParam(),
			mcp.WithString("granularity",
				mcp.Enum(string(storage.GranularityHour), string(storage.GranularityDay),
					string(storage.GranularityWeek), string(storage.GranularityMonth)),
				mcp.Description("Bucket size: hour, day, week or month. "+
					"Default scales with the range.")),
		}, rangeParams()...)...), s.mcpTimeseries)

	srv.AddTool(tool("get_top_pages",
		"The site's most-viewed pages, plus the pages visitors arrive on (entry) "+
			"and leave from (exit).",
		readOnly(),
		append([]mcp.ToolOption{siteParam(), limitParam()}, rangeParams()...)...,
	), s.mcpTopPages)

	srv.AddTool(tool("get_breakdown",
		"Traffic grouped by one dimension, busiest first: country, device, "+
			"browser, os, referrer, path, or a utm_* campaign field. Use this for "+
			"\"where is the traffic coming from\" and \"what are they browsing on\".",
		readOnly(),
		append([]mcp.ToolOption{
			siteParam(),
			mcp.WithString("dimension",
				mcp.Required(),
				mcp.Enum(dimensionNames()...),
				mcp.Description("What to group by.")),
			limitParam(),
		}, rangeParams()...)...), s.mcpBreakdown)

	srv.AddTool(tool("get_custom_events",
		"Custom events the site's tracking code recorded -- signups, clicks, "+
			"purchases -- with how often each fired and how many visitors fired "+
			"it. Name one event to get its property breakdown too.",
		readOnly(),
		append([]mcp.ToolOption{
			siteParam(),
			mcp.WithString("event_name",
				mcp.Description("One event's name, to also get the breakdown of "+
					"its properties.")),
			limitParam(),
		}, rangeParams()...)...), s.mcpEvents)

	srv.AddTool(tool("get_realtime_visitors",
		fmt.Sprintf("How many visitors are on the site right now, within the last "+
			"%d minutes. Also the quickest way to confirm that newly installed "+
			"tracking is working.", int(storage.RealtimeWindow.Minutes())),
		readOnly(), siteParam()), s.mcpRealtime)
}

func dimensionNames() []string {
	names := make([]string, 0, len(mcpDimensions))
	for _, d := range mcpDimensions {
		names = append(names, string(d))
	}
	return names
}

// siteRefJSON names which site a result is about, so an answer cannot be
// attributed to the wrong client after the fact.
type siteRefJSON struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`
}

func toSiteRefJSON(site storage.Site) siteRefJSON {
	return siteRefJSON{ID: site.ID, Name: site.Name, Domain: site.Domain}
}

// mcpSummaryJSON is the headline numbers, named for a reader rather than for a
// chart: a model has no axis labels to explain what "avg_duration" is in.
type mcpSummaryJSON struct {
	Visitors      int64   `json:"unique_visitors"`
	Pageviews     int64   `json:"pageviews"`
	Sessions      int64   `json:"sessions"`
	ViewsPerVisit float64 `json:"views_per_visit"`
	BouncePercent float64 `json:"bounce_rate_percent"`
	AvgSeconds    float64 `json:"avg_visit_seconds"`
}

func toMCPSummaryJSON(sum storage.Summary) mcpSummaryJSON {
	return mcpSummaryJSON{
		Visitors:      sum.Visitors,
		Pageviews:     sum.Pageviews,
		Sessions:      sum.Sessions,
		ViewsPerVisit: round1(sum.ViewsPerVisit()),
		BouncePercent: round1(sum.BounceRate * 100),
		AvgSeconds:    round1(sum.AvgDuration),
	}
}

// round1 trims a derived number to one decimal. More would imply precision
// these averages do not have, and would spend context saying so.
func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func (s *Server) mcpSummary(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	q, site, err := s.mcpQuery(ctx, req)
	if err != nil {
		return s.mcpSiteError(err)
	}

	current, err := s.events.Summary(ctx, q)
	if err != nil {
		return s.mcpBroke("read that site's summary", err)
	}

	out := struct {
		Site     siteRefJSON     `json:"site"`
		Period   periodJSON      `json:"period"`
		Summary  mcpSummaryJSON  `json:"summary"`
		Previous *mcpSummaryJSON `json:"previous_period,omitempty"`
		Change   *changeJSON     `json:"change_percent,omitempty"`
	}{
		Site:    toSiteRefJSON(site),
		Period:  toPeriodJSON(q),
		Summary: toMCPSummaryJSON(current),
	}

	if req.GetBool("compare", false) {
		prior, err := s.events.Summary(ctx, previous(q))
		if err != nil {
			return s.mcpBroke("read the previous period", err)
		}
		priorJSON := toMCPSummaryJSON(prior)
		out.Previous = &priorJSON
		out.Change = &changeJSON{
			Visitors:      percentChange(prior.Visitors, current.Visitors),
			Pageviews:     percentChange(prior.Pageviews, current.Pageviews),
			Sessions:      percentChange(prior.Sessions, current.Sessions),
			BounceRate:    percentChangeFloat(prior.BounceRate, current.BounceRate),
			AvgDuration:   percentChangeFloat(prior.AvgDuration, current.AvgDuration),
			ViewsPerVisit: percentChangeFloat(prior.ViewsPerVisit(), current.ViewsPerVisit()),
		}
	}

	return mcpJSON(out)
}

// changeJSON is the percent change against the previous period. Every field is
// nullable: growth from zero has no percentage, and null says "new" where 0 or
// 100 would both be a lie.
type changeJSON struct {
	Visitors      *float64 `json:"unique_visitors"`
	Pageviews     *float64 `json:"pageviews"`
	Sessions      *float64 `json:"sessions"`
	ViewsPerVisit *float64 `json:"views_per_visit"`
	BounceRate    *float64 `json:"bounce_rate"`
	AvgDuration   *float64 `json:"avg_visit_seconds"`
}

func (s *Server) mcpTimeseries(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	q, site, err := s.mcpQuery(ctx, req)
	if err != nil {
		return s.mcpSiteError(err)
	}

	granularity := storage.Granularity(strings.TrimSpace(req.GetString("granularity", "")))
	if granularity == "" {
		granularity = defaultGranularity(q)
	}
	if !granularity.Valid() {
		return mcpFail("granularity must be hour, day, week or month.")
	}

	// Refused rather than truncated: a silently shortened series looks like a
	// site that stopped getting traffic.
	if n := bucketCount(q, granularity); n > mcpMaxBuckets {
		return mcpFail(
			"That range at %s granularity is %d buckets, over the %d limit. "+
				"Ask for a coarser granularity or a shorter range.",
			granularity, n, mcpMaxBuckets)
	}

	buckets, err := s.events.Timeseries(ctx, q, granularity)
	if err != nil {
		return s.mcpBroke("read that site's traffic over time", err)
	}

	type point struct {
		Date      string `json:"date"`
		Visitors  int64  `json:"unique_visitors"`
		Pageviews int64  `json:"pageviews"`
	}

	out := struct {
		Site        siteRefJSON `json:"site"`
		Period      periodJSON  `json:"period"`
		Granularity string      `json:"granularity"`
		Buckets     []point     `json:"buckets"`
	}{
		Site:        toSiteRefJSON(site),
		Period:      toPeriodJSON(q),
		Granularity: string(granularity),
		Buckets:     make([]point, 0, len(buckets)),
	}

	layout := "2006-01-02"
	if granularity == storage.GranularityHour {
		layout = "2006-01-02T15:04Z"
	}
	for _, b := range buckets {
		out.Buckets = append(out.Buckets, point{
			Date:      b.TS.UTC().Format(layout),
			Visitors:  b.Visitors,
			Pageviews: b.Pageviews,
		})
	}

	return mcpJSON(out)
}

// bucketCount is how many points a range will produce at g. Approximate for
// week and month, which is all a limit check needs.
func bucketCount(q storage.Query, g storage.Granularity) int {
	span := q.To.Sub(q.From)

	var size time.Duration
	switch g {
	case storage.GranularityHour:
		size = time.Hour
	case storage.GranularityDay:
		size = 24 * time.Hour
	case storage.GranularityWeek:
		size = 7 * 24 * time.Hour
	default:
		size = 28 * 24 * time.Hour
	}
	return int(span/size) + 1
}

func (s *Server) mcpTopPages(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	q, site, err := s.mcpQuery(ctx, req)
	if err != nil {
		return s.mcpSiteError(err)
	}

	top, err := s.events.Breakdown(ctx, q, storage.DimPath)
	if err != nil {
		return s.mcpBroke("read that site's top pages", err)
	}
	entry, err := s.events.EntryPages(ctx, q)
	if err != nil {
		return s.mcpBroke("read that site's entry pages", err)
	}
	exit, err := s.events.ExitPages(ctx, q)
	if err != nil {
		return s.mcpBroke("read that site's exit pages", err)
	}

	return mcpJSON(struct {
		Site      siteRefJSON `json:"site"`
		Period    periodJSON  `json:"period"`
		TopPages  []countJSON `json:"top_pages"`
		EntryPage []countJSON `json:"entry_pages"`
		ExitPage  []countJSON `json:"exit_pages"`
	}{
		Site:      toSiteRefJSON(site),
		Period:    toPeriodJSON(q),
		TopPages:  toCountJSON(top),
		EntryPage: toCountJSON(entry),
		ExitPage:  toCountJSON(exit),
	})
}

func (s *Server) mcpBreakdown(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	q, site, err := s.mcpQuery(ctx, req)
	if err != nil {
		return s.mcpSiteError(err)
	}

	dimension := storage.Dimension(strings.TrimSpace(req.GetString("dimension", "")))
	// Checked against the whitelist, not merely non-empty: a dimension becomes
	// a column name in the SQL, which no bound parameter can carry.
	if !dimension.Valid() {
		return mcpFail("dimension must be one of: %s.",
			strings.Join(dimensionNames(), ", "))
	}

	rows, err := s.events.Breakdown(ctx, q, dimension)
	if err != nil {
		return s.mcpBroke("read that breakdown", err)
	}

	return mcpJSON(struct {
		Site      siteRefJSON `json:"site"`
		Period    periodJSON  `json:"period"`
		Dimension string      `json:"dimension"`
		Rows      []countJSON `json:"rows"`
	}{
		Site:      toSiteRefJSON(site),
		Period:    toPeriodJSON(q),
		Dimension: string(dimension),
		Rows:      toCountJSON(rows),
	})
}

func (s *Server) mcpEvents(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	q, site, err := s.mcpQuery(ctx, req)
	if err != nil {
		return s.mcpSiteError(err)
	}

	events, err := s.events.Events(ctx, q)
	if err != nil {
		return s.mcpBroke("read that site's custom events", err)
	}

	type eventRow struct {
		Name     string `json:"name"`
		Count    int64  `json:"count"`
		Visitors int64  `json:"unique_visitors"`
	}
	type propRow struct {
		Key   string `json:"key"`
		Value string `json:"value"`
		Count int64  `json:"count"`
	}

	out := struct {
		Site   siteRefJSON `json:"site"`
		Period periodJSON  `json:"period"`
		Events []eventRow  `json:"events"`
		Props  []propRow   `json:"properties,omitempty"`
	}{
		Site:   toSiteRefJSON(site),
		Period: toPeriodJSON(q),
		Events: make([]eventRow, 0, len(events)),
	}
	for _, e := range events {
		out.Events = append(out.Events, eventRow{
			Name: e.Name, Count: e.Count, Visitors: e.Visitors,
		})
	}

	if name := strings.TrimSpace(req.GetString("event_name", "")); name != "" {
		props, err := s.events.EventProps(ctx, q, name)
		if err != nil {
			return s.mcpBroke("read that event's properties", err)
		}
		out.Props = make([]propRow, 0, len(props))
		for _, p := range props {
			out.Props = append(out.Props, propRow{Key: p.Key, Value: p.Value, Count: p.Count})
		}
	}

	return mcpJSON(out)
}

func (s *Server) mcpRealtime(
	ctx context.Context, req mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	site, err := s.mcpSite(ctx, req.GetString("site", ""))
	if err != nil {
		return s.mcpSiteError(err)
	}

	visitors, err := s.events.Realtime(ctx, site.ID)
	if err != nil {
		return s.mcpBroke("read that site's live visitors", err)
	}

	return mcpJSON(struct {
		Site          siteRefJSON `json:"site"`
		Visitors      int64       `json:"visitors_now"`
		WindowMinutes int         `json:"window_minutes"`
	}{
		Site:          toSiteRefJSON(site),
		Visitors:      visitors,
		WindowMinutes: int(storage.RealtimeWindow.Minutes()),
	})
}
