package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchWeb(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"golang","number_of_results":2,"results":[{"title":"Go","url":"https://go.dev","content":"The Go Programming Language","engine":"duckduckgo"},{"title":"Docs","url":"https://go.dev/doc","content":"Documentation","engine":"google"}]}`))
	}))
	defer ts.Close()

	a := newApp(config{SearXNGURL: ts.URL, UserAgent: "test"})
	_, out, err := a.handleSearchWeb(context.Background(), nil, searchWebInput{Query: "golang", MaxResults: 1})
	if err != nil {
		t.Fatalf("handleSearchWeb failed: %v", err)
	}
	if out.Count != 1 || len(out.Results) != 1 || out.Results[0].Title != "Go" {
		t.Fatalf("unexpected output: %+v", out)
	}
}

func TestFetchPageSSRFBlocked(t *testing.T) {
	a := newApp(config{UserAgent: "test"})
	for _, blocked := range []string{"http://127.0.0.1:8080/", "http://192.168.0.1/", "http://10.96.0.1/"} {
		if _, _, err := a.handleFetchPage(context.Background(), nil, fetchPageInput{URL: blocked}); err == nil {
			t.Fatalf("expected SSRF block for %s, got nil", blocked)
		}
	}
	if isPublicIP(net.ParseIP("100.100.1.1")) {
		t.Fatalf("expected CGNAT/Tailscale IP to be blocked")
	}
	if !isPublicIP(net.ParseIP("1.1.1.1")) {
		t.Fatalf("expected 1.1.1.1 to be public")
	}
}

func TestFetchPageHTMLToText(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><style>body{color:red}</style></head><body><script>alert(1)</script><h1>Hello</h1><p>World &amp; Friends</p></body></html>`))
	}))
	defer ts.Close()

	a := newApp(config{UserAgent: "test"})
	a.allowLocalURL = true
	_, out, err := a.handleFetchPage(context.Background(), nil, fetchPageInput{URL: ts.URL, MaxChars: 100})
	if err != nil {
		t.Fatalf("handleFetchPage failed: %v", err)
	}
	if !strings.Contains(out.Text, "Hello") || !strings.Contains(out.Text, "World & Friends") || strings.Contains(out.Text, "alert") {
		t.Fatalf("unexpected extracted text: %q", out.Text)
	}
}

func TestProPublicaSearchAndOrg(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/search.json":
			if r.URL.Query().Get("state[id]") != "TX" {
				http.Error(w, "missing state", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"total_results":1,"cur_page":0,"num_pages":1,"organizations":[{"ein":530196605,"name":"Test Org","city":"Austin","state":"TX","subsection_code":3}]}`))
		case r.URL.Path == "/organizations/530196605.json":
			_, _ = w.Write([]byte(`{"organization":{"ein":530196605,"name":"Test Org","city":"Austin","state":"TX","subsection_code":3},"filings_with_data":[{"tax_prd_yr":2024,"formtype":0,"totrevenue":1000,"totfuncexpns":800,"totassetsend":5000,"totliabend":1000}],"filings_without_data":[{"tax_prd_yr":2010,"formtype":0}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	a := newApp(config{ProPublicaAPIURL: ts.URL, UserAgent: "test"})
	_, searchOut, err := a.handleSearchNonprofits(context.Background(), nil, searchNonprofitsInput{Query: "test", State: "tx"})
	if err != nil || searchOut.TotalResults != 1 || searchOut.Organizations[0].EIN != 530196605 {
		t.Fatalf("unexpected search output: %+v err=%v", searchOut, err)
	}

	_, orgOut, err := a.handleGetOrganization(context.Background(), nil, getOrganizationInput{EIN: "53-0196605"})
	if err != nil {
		t.Fatalf("handleGetOrganization failed: %v", err)
	}
	if orgOut.EIN != "53-0196605" || orgOut.Subsection != "501(c)(3)" || len(orgOut.FilingsWithData) != 1 {
		t.Fatalf("unexpected org output: %+v", orgOut)
	}
	if orgOut.FilingsWithData[0].FormType != "990" || orgOut.FilingsWithData[0].NetAssetsEnd == nil || *orgOut.FilingsWithData[0].NetAssetsEnd != 4000 {
		t.Fatalf("unexpected filing summary: %+v", orgOut.FilingsWithData[0])
	}
}
