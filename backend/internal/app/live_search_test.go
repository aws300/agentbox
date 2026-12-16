package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestLiveSearch drives web search through the real server against the real
// AgentCore Web Search API (ambient AWS credentials, AWS_REGION, default
// us-west-2). It makes about ten InvokeWebSearch calls.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -count=1 -run TestLiveSearch ./internal/app/
func TestLiveSearch(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to call the real Web Search API")
	}

	is := newIssuer(t)
	base, _ := start(t, is, newPKI(t))
	token := is.token(t, base, "alice", "search:use")

	const query = "Amazon Bedrock AgentCore"

	t.Run("result mapping and max_results", func(t *testing.T) {
		results := searchREST(t, base, token, fmt.Sprintf(`{"query":%q,"maxResults":3}`, query))
		if len(results) == 0 || len(results) > 3 {
			t.Fatalf("want 1 to 3 results, got %d", len(results))
		}

		for _, r := range results {
			u, err := url.Parse(r.URL)
			if err != nil || u.Scheme == "" || u.Host == "" || r.Title == "" || r.Text == "" {
				t.Errorf("a result must have a title, an absolute URL and text: title=%q url=%q text=%d bytes",
					r.Title, r.URL, len(r.Text))
			}
		}

		one := searchREST(t, base, token, fmt.Sprintf(`{"query":%q,"maxResults":1}`, query))
		if len(one) != 1 {
			t.Errorf("maxResults 1: got %d results", len(one))
		}

		many := searchREST(t, base, token, fmt.Sprintf(`{"query":%q,"maxResults":25}`, query))
		if len(many) <= 3 || len(many) > 25 {
			t.Errorf("maxResults 25: got %d results", len(many))
		}

		t.Logf("maxResults 3, 1, 25 returned %d, %d, %d results", len(results), len(one), len(many))
	})

	t.Run("include and exclude domains", func(t *testing.T) {
		only := searchREST(t, base, token,
			fmt.Sprintf(`{"query":%q,"maxResults":10,"includeDomains":["docs.aws.amazon.com"]}`, query))
		if len(only) == 0 {
			t.Fatal("includeDomains: no results")
		}

		for _, r := range only {
			if host(r.URL) != "docs.aws.amazon.com" {
				t.Errorf("includeDomains [docs.aws.amazon.com] returned %s", host(r.URL))
			}
		}

		// A root domain matches its subdomains, in both lists.
		root := searchREST(t, base, token,
			fmt.Sprintf(`{"query":%q,"maxResults":10,"includeDomains":["amazon.com"]}`, query))
		subdomains := 0

		for _, r := range root {
			h := host(r.URL)
			if h != "amazon.com" && !strings.HasSuffix(h, ".amazon.com") {
				t.Errorf("includeDomains [amazon.com] returned %s", h)
			}

			if strings.HasSuffix(h, ".amazon.com") {
				subdomains++
			}
		}

		if subdomains == 0 {
			t.Errorf("includeDomains [amazon.com] returned no subdomain in %d results", len(root))
		}

		without := searchREST(t, base, token,
			fmt.Sprintf(`{"query":%q,"maxResults":25,"excludeDomains":["amazon.com"]}`, query))
		if len(without) == 0 {
			t.Fatal("excludeDomains: no results")
		}

		for _, r := range without {
			if h := host(r.URL); h == "amazon.com" || strings.HasSuffix(h, ".amazon.com") {
				t.Errorf("excludeDomains [amazon.com] returned %s", h)
			}
		}
	})

	t.Run("published date filter", func(t *testing.T) {
		after := time.Now().AddDate(0, 0, -30).UTC().Truncate(time.Second)
		recent := searchREST(t, base, token, fmt.Sprintf(
			`{"query":%q,"maxResults":10,"publishedAfter":%q}`, query, after.Format(time.RFC3339)))

		if len(recent) == 0 {
			t.Fatal("publishedAfter: no results")
		}

		for _, r := range recent {
			if r.PublishTime.IsZero() || r.PublishTime.Before(after) {
				t.Errorf("publishedAfter %s returned a page published %s", after.Format(time.DateOnly), r.PublishTime)
			}
		}

		before := time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC)
		old := searchREST(t, base, token, fmt.Sprintf(
			`{"query":"AWS Lambda","maxResults":10,"publishedBefore":%q}`, before.Format(time.RFC3339)))

		if len(old) == 0 {
			t.Fatal("publishedBefore: no results")
		}

		for _, r := range old {
			if r.PublishTime.IsZero() || r.PublishTime.After(before) {
				t.Errorf("publishedBefore %s returned a page published %s", before.Format(time.DateOnly), r.PublishTime)
			}
		}
	})

	t.Run("country is accepted as userLocation", func(t *testing.T) {
		// architecture §12 item 20: InvokeWebSearch takes userLocation.
		for _, country := range []string{"US", "JP", "DE"} {
			results := searchREST(t, base, token,
				fmt.Sprintf(`{"query":"local news today","maxResults":5,"country":%q}`, country))
			if len(results) == 0 {
				t.Errorf("country %s: no results", country)
			}

			hosts := make([]string, 0, len(results))
			for _, r := range results {
				hosts = append(hosts, host(r.URL))
			}

			t.Logf("country %s: %s", country, strings.Join(hosts, ", "))
		}

		// A code that is well-formed but not a country is refused by AWS with
		// a ValidationException, which the caller sees as a bad request.
		r := call(t, http.MethodPost, base+"/v1/search", token, `{"query":"local news today","country":"ZZ"}`)
		if r.status != http.StatusBadRequest {
			t.Errorf("country ZZ: status %d: %s", r.status, r.body)
		}
	})

	t.Run("a bad request is refused before AWS is called", func(t *testing.T) {
		for _, body := range []string{
			`{"query":""}`, `{"query":"x","maxResults":26}`, `{"query":"x","country":"USA"}`,
			`{"query":"x","includeDomains":["https://example.com/a"]}`,
		} {
			r := call(t, http.MethodPost, base+"/v1/search", token, body)
			if r.status != http.StatusBadRequest {
				t.Errorf("%s: status %d: %s", body, r.status, r.body)
			}
		}

		r := call(t, http.MethodPost, base+"/v1/search", is.token(t, base, "alice", "box:use"), `{"query":"x"}`)
		if r.status != http.StatusForbidden {
			t.Errorf("without search:use: status %d: %s", r.status, r.body)
		}
	})

	t.Run("the MCP tool web_search", func(t *testing.T) {
		res, err := mcpSession(t, base, token).CallTool(context.Background(), &sdk.CallToolParams{
			Name: "web_search",
			Arguments: map[string]any{
				"query": query, "max_results": 2, "include_domains": []string{"aws.amazon.com"},
				"published_after": "2025-01-01", "country": "US",
			},
		})
		if err != nil || res.IsError || len(res.Content) == 0 {
			t.Fatalf("web_search: %v %+v", err, res)
		}

		text, ok := res.Content[0].(*sdk.TextContent)
		if !ok || !strings.Contains(text.Text, "UNTRUSTED") || !strings.Contains(text.Text, "aws.amazon.com") ||
			!strings.Contains(text.Text, "[1] ") || strings.Contains(text.Text, "[3] ") {
			t.Errorf("web_search text: %+v", res.Content[0])
		}

		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}

		var structured struct {
			Results []struct {
				Title string `json:"title"`
				URL   string `json:"url"`
				Text  string `json:"text"`
			} `json:"results"`
		}

		err = json.Unmarshal(raw, &structured)
		if err != nil || len(structured.Results) == 0 || len(structured.Results) > 2 {
			t.Fatalf("web_search structured content: %v: %s", err, raw)
		}

		for _, r := range structured.Results {
			if !strings.HasSuffix(host(r.URL), "aws.amazon.com") || r.Title == "" {
				t.Errorf("web_search result: title=%q url=%q", r.Title, r.URL)
			}
		}
	})
}

type searchResult struct {
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	Text        string    `json:"text"`
	PublishTime time.Time `json:"publishTime"`
}

func searchREST(t *testing.T, base, token, body string) []searchResult {
	t.Helper()

	r := call(t, http.MethodPost, base+"/v1/search", token, body)
	if r.status != http.StatusOK {
		t.Fatalf("POST /v1/search %s: status %d: %s", body, r.status, r.body)
	}

	var out struct {
		Results []searchResult `json:"results"`
	}

	err := json.Unmarshal(r.body, &out)
	if err != nil {
		t.Fatalf("POST /v1/search: %v: %s", err, r.body)
	}

	return out.Results
}

func host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	return strings.ToLower(u.Hostname())
}
