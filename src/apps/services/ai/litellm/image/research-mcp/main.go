package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type config struct {
	ListenAddr       string
	SearXNGURL       string
	ProPublicaAPIURL string
	UserAgent        string
}

func loadConfig() config {
	return config{
		ListenAddr:       envOr("LISTEN_ADDR", ":8080"),
		SearXNGURL:       strings.TrimRight(envOr("SEARXNG_URL", "http://searxng.litellm.svc.cluster.local:8080"), "/"),
		ProPublicaAPIURL: strings.TrimRight(envOr("PROPUBLICA_API_URL", "https://projects.propublica.org/nonprofits/api/v2"), "/"),
		UserAgent:        envOr("USER_AGENT", "homelab-research-mcp/1.0 (+https://github.com/gaahrdner/homelab)"),
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

type metrics struct {
	mu        sync.Mutex
	calls     map[string]uint64
	durations map[string]float64
}

func newMetrics() *metrics {
	return &metrics{
		calls:     make(map[string]uint64),
		durations: make(map[string]float64),
	}
}

func (m *metrics) observe(tool, status string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[tool+"\x00"+status]++
	m.durations[tool] += d.Seconds()
}

func (m *metrics) serveHTTP(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintln(w, "# HELP research_mcp_tool_calls_total Total MCP tool invocations.")
	fmt.Fprintln(w, "# TYPE research_mcp_tool_calls_total counter")
	for k, v := range m.calls {
		parts := strings.SplitN(k, "\x00", 2)
		fmt.Fprintf(w, "research_mcp_tool_calls_total{tool=%q,status=%q} %d\n", parts[0], parts[1], v)
	}
	fmt.Fprintln(w, "# HELP research_mcp_tool_duration_seconds_sum Cumulative MCP tool execution duration in seconds.")
	fmt.Fprintln(w, "# TYPE research_mcp_tool_duration_seconds_sum counter")
	for k, v := range m.durations {
		fmt.Fprintf(w, "research_mcp_tool_duration_seconds_sum{tool=%q} %.6f\n", k, v)
	}
}

type app struct {
	cfg           config
	httpClient    *http.Client
	safeClient    *http.Client
	metrics       *metrics
	allowLocalURL bool // test-only bypass for fetch_page SSRF check
}

func newApp(cfg config) *app {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          50,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	safeTransport := &http.Transport{
		DialContext:           safeDialContext,
		MaxIdleConns:          20,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &app{
		cfg: cfg,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
		},
		safeClient: &http.Client{
			Transport: safeTransport,
			Timeout:   20 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
					return fmt.Errorf("disallowed redirect scheme: %s", req.URL.Scheme)
				}
				return nil
			},
		},
		metrics: newMetrics(),
	}
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// Block CGNAT 100.64.0.0/10 (Tailscale)
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return false
		}
	}
	return true
}

func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ipAddr := range ips {
		if !isPublicIP(ipAddr.IP) {
			return nil, fmt.Errorf("blocked non-public address %s for host %s", ipAddr.IP.String(), host)
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}

// --- Web Search (SearXNG) ---

type searchWebInput struct {
	Query      string `json:"query" jsonschema:"The search query string"`
	Categories string `json:"categories,omitempty" jsonschema:"Optional SearXNG categories (e.g. general, news, science, it, files)"`
	TimeRange  string `json:"time_range,omitempty" jsonschema:"Optional recency filter: day, week, month, or year"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"Maximum number of results to return (default 10, max 25)"`
}

type searxngResponse struct {
	Query           string          `json:"query"`
	NumberOfResults int             `json:"number_of_results"`
	Results         []searxngResult `json:"results"`
}

type searxngResult struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Content       string   `json:"content"`
	Engine        string   `json:"engine"`
	Engines       []string `json:"engines,omitempty"`
	PublishedDate string   `json:"publishedDate,omitempty"`
	Score         float64  `json:"score,omitempty"`
}

type searchWebOutput struct {
	Query   string          `json:"query"`
	Count   int             `json:"count"`
	Results []searxngResult `json:"results"`
}

func (a *app) handleSearchWeb(ctx context.Context, _ *mcp.CallToolRequest, in searchWebInput) (*mcp.CallToolResult, searchWebOutput, error) {
	start := time.Now()
	query := strings.TrimSpace(in.Query)
	if query == "" {
		a.metrics.observe("search_web", "invalid", time.Since(start))
		return nil, searchWebOutput{}, errors.New("query is required")
	}

	maxResults := in.MaxResults
	if maxResults <= 0 {
		maxResults = 10
	}
	if maxResults > 25 {
		maxResults = 25
	}

	params := url.Values{}
	params.Set("q", query)
	params.Set("format", "json")
	if c := strings.TrimSpace(in.Categories); c != "" {
		params.Set("categories", c)
	}
	if tr := strings.TrimSpace(in.TimeRange); tr != "" {
		params.Set("time_range", tr)
	}

	reqURL := a.cfg.SearXNGURL + "/search?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		a.metrics.observe("search_web", "error", time.Since(start))
		return nil, searchWebOutput{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", a.cfg.UserAgent)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		a.metrics.observe("search_web", "error", time.Since(start))
		return nil, searchWebOutput{}, fmt.Errorf("searxng request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		a.metrics.observe("search_web", "error", time.Since(start))
		return nil, searchWebOutput{}, fmt.Errorf("read searxng response: %w", err)
	}
	if resp.StatusCode >= 400 {
		a.metrics.observe("search_web", "http_error", time.Since(start))
		return nil, searchWebOutput{}, fmt.Errorf("searxng returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed searxngResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		a.metrics.observe("search_web", "error", time.Since(start))
		return nil, searchWebOutput{}, fmt.Errorf("decode searxng JSON: %w", err)
	}

	results := parsed.Results
	if len(results) > maxResults {
		results = results[:maxResults]
	}

	out := searchWebOutput{
		Query:   query,
		Count:   len(results),
		Results: results,
	}
	a.metrics.observe("search_web", "ok", time.Since(start))
	return nil, out, nil
}

// --- Fetch Page ---

type fetchPageInput struct {
	URL      string `json:"url" jsonschema:"Public HTTP or HTTPS URL to fetch and extract readable text from"`
	MaxChars int    `json:"max_chars,omitempty" jsonschema:"Maximum characters of extracted text to return (default 12000, max 40000)"`
}

type fetchPageOutput struct {
	URL         string `json:"url"`
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type"`
	Truncated   bool   `json:"truncated"`
	Text        string `json:"text"`
}

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style|noscript|svg)[^>]*>.*?</(script|style|noscript|svg)>`)
	reHTMLTag     = regexp.MustCompile(`(?s)<[^>]+>`)
	reWhitespace  = regexp.MustCompile(`[ \t\r\f\v]+`)
	reMultiLine   = regexp.MustCompile(`\n{3,}`)
)

func htmlToText(raw string) string {
	s := reScriptStyle.ReplaceAllString(raw, " ")
	s = strings.ReplaceAll(s, "</p>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = strings.ReplaceAll(s, "</div>", "\n")
	s = strings.ReplaceAll(s, "</li>", "\n")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = reWhitespace.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	s = strings.Join(lines, "\n")
	s = reMultiLine.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func (a *app) handleFetchPage(ctx context.Context, _ *mcp.CallToolRequest, in fetchPageInput) (*mcp.CallToolResult, fetchPageOutput, error) {
	start := time.Now()
	target := strings.TrimSpace(in.URL)
	parsedURL, err := url.Parse(target)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		a.metrics.observe("fetch_page", "invalid", time.Since(start))
		return nil, fetchPageOutput{}, errors.New("valid http or https url is required")
	}

	maxChars := in.MaxChars
	if maxChars <= 0 {
		maxChars = 12000
	}
	if maxChars > 40000 {
		maxChars = 40000
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		a.metrics.observe("fetch_page", "error", time.Since(start))
		return nil, fetchPageOutput{}, err
	}
	req.Header.Set("User-Agent", a.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9,*/*;q=0.1")

	client := a.safeClient
	if a.allowLocalURL {
		client = a.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		a.metrics.observe("fetch_page", "error", time.Since(start))
		return nil, fetchPageOutput{}, fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		a.metrics.observe("fetch_page", "error", time.Since(start))
		return nil, fetchPageOutput{}, fmt.Errorf("read response: %w", err)
	}

	ct := resp.Header.Get("Content-Type")
	text := string(body)
	if strings.Contains(strings.ToLower(ct), "html") || strings.Contains(strings.ToLower(text[:min(len(text), 512)]), "<html") {
		text = htmlToText(text)
	}

	truncated := false
	runes := []rune(text)
	if len(runes) > maxChars {
		text = string(runes[:maxChars])
		truncated = true
	}

	out := fetchPageOutput{
		URL:         resp.Request.URL.String(),
		StatusCode:  resp.StatusCode,
		ContentType: ct,
		Truncated:   truncated,
		Text:        text,
	}
	a.metrics.observe("fetch_page", "ok", time.Since(start))
	return nil, out, nil
}

// --- ProPublica Nonprofit Explorer (IRS Form 990) ---

type searchNonprofitsInput struct {
	Query  string `json:"query" jsonschema:"Organization name, keyword, or EIN to search in ProPublica Nonprofit Explorer"`
	State  string `json:"state,omitempty" jsonschema:"Optional 2-letter US state abbreviation (e.g. TX, CA, NY)"`
	NTEEID int    `json:"ntee_id,omitempty" jsonschema:"Optional NTEE major group ID (1-10)"`
	CCode  int    `json:"c_code,omitempty" jsonschema:"Optional IRS 501(c) subsection code (e.g. 3 for 501(c)(3))"`
	Page   int    `json:"page,omitempty" jsonschema:"Optional 0-indexed page number (default 0)"`
}

type propublicaOrgSummary struct {
	EIN            int     `json:"ein"`
	Name           string  `json:"name"`
	City           string  `json:"city"`
	State          string  `json:"state"`
	NTEECode       *string `json:"ntee_code,omitempty"`
	SubsectionCode int     `json:"subsection_code,omitempty"`
	Score          float64 `json:"score,omitempty"`
}

type propublicaSearchResponse struct {
	TotalResults  int                    `json:"total_results"`
	CurPage       int                    `json:"cur_page"`
	NumPages      int                    `json:"num_pages"`
	Organizations []propublicaOrgSummary `json:"organizations"`
}

func (a *app) handleSearchNonprofits(ctx context.Context, _ *mcp.CallToolRequest, in searchNonprofitsInput) (*mcp.CallToolResult, propublicaSearchResponse, error) {
	start := time.Now()
	q := strings.TrimSpace(in.Query)
	if q == "" {
		a.metrics.observe("search_nonprofits", "invalid", time.Since(start))
		return nil, propublicaSearchResponse{}, errors.New("query is required")
	}

	params := url.Values{}
	params.Set("q", q)
	if st := strings.ToUpper(strings.TrimSpace(in.State)); st != "" {
		params.Set("state[id]", st)
	}
	if in.NTEEID > 0 {
		params.Set("ntee[id]", strconv.Itoa(in.NTEEID))
	}
	if in.CCode > 0 {
		params.Set("c_code[id]", strconv.Itoa(in.CCode))
	}
	if in.Page > 0 {
		params.Set("page", strconv.Itoa(in.Page))
	}

	reqURL := a.cfg.ProPublicaAPIURL + "/search.json?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		a.metrics.observe("search_nonprofits", "error", time.Since(start))
		return nil, propublicaSearchResponse{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", a.cfg.UserAgent)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		a.metrics.observe("search_nonprofits", "error", time.Since(start))
		return nil, propublicaSearchResponse{}, fmt.Errorf("propublica search failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		a.metrics.observe("search_nonprofits", "error", time.Since(start))
		return nil, propublicaSearchResponse{}, err
	}
	if resp.StatusCode >= 400 {
		a.metrics.observe("search_nonprofits", "http_error", time.Since(start))
		return nil, propublicaSearchResponse{}, fmt.Errorf("propublica returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed propublicaSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		a.metrics.observe("search_nonprofits", "error", time.Since(start))
		return nil, propublicaSearchResponse{}, fmt.Errorf("decode propublica search JSON: %w", err)
	}

	a.metrics.observe("search_nonprofits", "ok", time.Since(start))
	return nil, parsed, nil
}

type getOrganizationInput struct {
	EIN        string `json:"ein" jsonschema:"9-digit IRS Employer Identification Number (with or without hyphen, e.g. 53-0196605 or 530196605)"`
	MaxFilings int    `json:"max_filings,omitempty" jsonschema:"Maximum number of Form 990 filings with data to include (default 10, max 25)"`
}

type propublicaRawOrgResponse struct {
	Organization struct {
		EIN              int      `json:"ein"`
		Name             string   `json:"name"`
		Address          string   `json:"address"`
		City             string   `json:"city"`
		State            string   `json:"state"`
		Zipcode          string   `json:"zipcode"`
		NTEECode         *string  `json:"ntee_code"`
		SubsectionCode   int      `json:"subsection_code"`
		RulingDate       *string  `json:"ruling_date"`
		Deductibility    int      `json:"deductibility_code"`
		AssetAmount      *float64 `json:"asset_amount"`
		IncomeAmount     *float64 `json:"income_amount"`
		RevenueAmount    *float64 `json:"revenue_amount"`
	} `json:"organization"`
	FilingsWithData []struct {
		TaxPrdYr     int      `json:"tax_prd_yr"`
		FormType     int      `json:"formtype"`
		TotRevenue   *float64 `json:"totrevenue"`
		TotFuncExpns *float64 `json:"totfuncexpns"`
		TotAssetsEnd *float64 `json:"totassetsend"`
		TotLiabEnd   *float64 `json:"totliabend"`
		PDFURL       *string  `json:"pdf_url"`
	} `json:"filings_with_data"`
	FilingsWithoutData []struct {
		TaxPrdYr int     `json:"tax_prd_yr"`
		FormType int     `json:"formtype"`
		PDFURL   *string `json:"pdf_url"`
	} `json:"filings_without_data"`
}

type filingSummary struct {
	TaxYear          int      `json:"tax_year"`
	FormType         string   `json:"form_type"`
	TotalRevenue     *float64 `json:"total_revenue,omitempty"`
	TotalExpenses    *float64 `json:"total_expenses,omitempty"`
	TotalAssetsEnd   *float64 `json:"total_assets_end,omitempty"`
	TotalLiabilities *float64 `json:"total_liabilities_end,omitempty"`
	NetAssetsEnd     *float64 `json:"net_assets_end,omitempty"`
	PDFURL           *string  `json:"pdf_url,omitempty"`
}

type getOrganizationOutput struct {
	EIN                 string          `json:"ein"`
	Name                string          `json:"name"`
	Address             string          `json:"address,omitempty"`
	City                string          `json:"city,omitempty"`
	State               string          `json:"state,omitempty"`
	Zipcode             string          `json:"zipcode,omitempty"`
	NTEECode            *string         `json:"ntee_code,omitempty"`
	Subsection          string          `json:"subsection"`
	RulingDate          *string         `json:"ruling_date,omitempty"`
	AssetAmount         *float64        `json:"asset_amount,omitempty"`
	IncomeAmount        *float64        `json:"income_amount,omitempty"`
	RevenueAmount       *float64        `json:"revenue_amount,omitempty"`
	ProPublicaURL       string          `json:"propublica_url"`
	FilingsWithData     []filingSummary `json:"filings_with_data"`
	OlderPDFFilingCount int             `json:"older_pdf_filing_count"`
}

func formTypeLabel(code int) string {
	switch code {
	case 0:
		return "990"
	case 1:
		return "990-EZ"
	case 2:
		return "990-PF"
	default:
		return fmt.Sprintf("type-%d", code)
	}
}

func normalizeEIN(raw string) (string, error) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, raw)
	if len(digits) != 9 {
		return "", fmt.Errorf("EIN must contain exactly 9 digits, got %q", raw)
	}
	return digits, nil
}

func (a *app) handleGetOrganization(ctx context.Context, _ *mcp.CallToolRequest, in getOrganizationInput) (*mcp.CallToolResult, getOrganizationOutput, error) {
	start := time.Now()
	ein, err := normalizeEIN(in.EIN)
	if err != nil {
		a.metrics.observe("get_organization", "invalid", time.Since(start))
		return nil, getOrganizationOutput{}, err
	}

	maxFilings := in.MaxFilings
	if maxFilings <= 0 {
		maxFilings = 10
	}
	if maxFilings > 25 {
		maxFilings = 25
	}

	reqURL := fmt.Sprintf("%s/organizations/%s.json", a.cfg.ProPublicaAPIURL, ein)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		a.metrics.observe("get_organization", "error", time.Since(start))
		return nil, getOrganizationOutput{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", a.cfg.UserAgent)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		a.metrics.observe("get_organization", "error", time.Since(start))
		return nil, getOrganizationOutput{}, fmt.Errorf("propublica org request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		a.metrics.observe("get_organization", "error", time.Since(start))
		return nil, getOrganizationOutput{}, err
	}
	if resp.StatusCode == http.StatusNotFound {
		a.metrics.observe("get_organization", "not_found", time.Since(start))
		return nil, getOrganizationOutput{}, fmt.Errorf("organization with EIN %s not found in ProPublica", ein)
	}
	if resp.StatusCode >= 400 {
		a.metrics.observe("get_organization", "http_error", time.Since(start))
		return nil, getOrganizationOutput{}, fmt.Errorf("propublica returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var raw propublicaRawOrgResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		a.metrics.observe("get_organization", "error", time.Since(start))
		return nil, getOrganizationOutput{}, fmt.Errorf("decode propublica organization JSON: %w", err)
	}

	filings := make([]filingSummary, 0, min(len(raw.FilingsWithData), maxFilings))
	for i, f := range raw.FilingsWithData {
		if i >= maxFilings {
			break
		}
		var netAssets *float64
		if f.TotAssetsEnd != nil && f.TotLiabEnd != nil {
			v := *f.TotAssetsEnd - *f.TotLiabEnd
			netAssets = &v
		}
		filings = append(filings, filingSummary{
			TaxYear:          f.TaxPrdYr,
			FormType:         formTypeLabel(f.FormType),
			TotalRevenue:     f.TotRevenue,
			TotalExpenses:    f.TotFuncExpns,
			TotalAssetsEnd:   f.TotAssetsEnd,
			TotalLiabilities: f.TotLiabEnd,
			NetAssetsEnd:     netAssets,
			PDFURL:           f.PDFURL,
		})
	}

	out := getOrganizationOutput{
		EIN:                 ein[:2] + "-" + ein[2:],
		Name:                raw.Organization.Name,
		Address:             raw.Organization.Address,
		City:                raw.Organization.City,
		State:               raw.Organization.State,
		Zipcode:             raw.Organization.Zipcode,
		NTEECode:            raw.Organization.NTEECode,
		Subsection:          fmt.Sprintf("501(c)(%d)", raw.Organization.SubsectionCode),
		RulingDate:          raw.Organization.RulingDate,
		AssetAmount:         raw.Organization.AssetAmount,
		IncomeAmount:        raw.Organization.IncomeAmount,
		RevenueAmount:       raw.Organization.RevenueAmount,
		ProPublicaURL:       fmt.Sprintf("https://projects.propublica.org/nonprofits/organizations/%s", ein),
		FilingsWithData:     filings,
		OlderPDFFilingCount: len(raw.FilingsWithoutData),
	}
	a.metrics.observe("get_organization", "ok", time.Since(start))
	return nil, out, nil
}

func (a *app) newWebSearchServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "web-search-mcp",
		Version: "1.0.0",
	}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_web",
		Description: "Search the web using self-hosted SearXNG. Returns titles, URLs, snippets, and dates.",
	}, a.handleSearchWeb)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "fetch_page",
		Description: "Fetch a public HTTP/HTTPS web page and extract clean readable text (blocks private/internal IPs).",
	}, a.handleFetchPage)
	return s
}

func (a *app) newProPublicaServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "propublica-990-mcp",
		Version: "1.0.0",
	}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_nonprofits",
		Description: "Search US tax-exempt nonprofits in ProPublica Nonprofit Explorer (IRS Form 990 database) by name, keyword, state, NTEE category, or 501(c) subsection.",
	}, a.handleSearchNonprofits)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_organization",
		Description: "Look up a US nonprofit by 9-digit EIN in ProPublica Nonprofit Explorer and return organization details plus a financial summary of IRS Form 990 filings (revenue, expenses, assets, liabilities, PDF links).",
	}, a.handleGetOrganization)
	return s
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/metrics", a.metrics.serveHTTP)

	webHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return a.newWebSearchServer()
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	mux.Handle("/web-search/mcp", webHandler)
	mux.Handle("/web-search/mcp/", webHandler)

	ppHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return a.newProPublicaServer()
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	mux.Handle("/propublica-990/mcp", ppHandler)
	mux.Handle("/propublica-990/mcp/", ppHandler)

	return mux
}

func main() {
	cfg := loadConfig()
	a := newApp(cfg)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		slog.Info("starting research-mcp", "addr", cfg.ListenAddr, "searxng", cfg.SearXNGURL, "propublica", cfg.ProPublicaAPIURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
