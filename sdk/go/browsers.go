package agentbox

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// Browser is one cloud browser session.
type Browser struct {
	// ID is server-generated, random and opaque.
	ID          string    `json:"browserId"`
	Name        string    `json:"name"`
	Environment string    `json:"environment"`
	State       State     `json:"state"`
	Control     Control   `json:"control"`
	CreateTime  time.Time `json:"createTime"`
	ExpireTime  time.Time `json:"expireTime"`
}

// StartBrowserRequest starts a browser in an admin-defined browser environment.
type StartBrowserRequest struct {
	// Environment defaults to "browser".
	Environment string `json:"environment,omitempty"`
	// Name is optional and makes the start safe to retry.
	Name string `json:"name,omitempty"`
	// Profile is the optional name of one of the caller's saved profiles (cookies, storage).
	Profile string `json:"profile,omitempty"`
}

type browserResponse struct {
	Browser *Browser `json:"browser"`
}

func (r *browserResponse) get() (*Browser, error) {
	if r.Browser == nil {
		return nil, fmt.Errorf("agentbox: the response has no browser")
	}

	return r.Browser, nil
}

// StartBrowser starts a browser. A named start answered with CodeUnavailable is retried (see
// WithCreateRetries).
func (c *Client) StartBrowser(ctx context.Context, req StartBrowserRequest) (*Browser, error) {
	var out browserResponse

	err := c.retryCreate(ctx, req.Name != "", func() error {
		return c.unary(ctx, "BrowserService", "StartBrowser", req, &out)
	})
	if err != nil {
		return nil, err
	}

	return out.get()
}

// GetBrowser returns one of the caller's browsers.
func (c *Client) GetBrowser(ctx context.Context, browserID string) (*Browser, error) {
	var out browserResponse
	if err := c.unary(ctx, "BrowserService", "GetBrowser", map[string]string{"browserId": browserID}, &out); err != nil {
		return nil, err
	}

	return out.get()
}

// ListBrowsers lists the caller's browsers that are not stopped.
func (c *Client) ListBrowsers(ctx context.Context) ([]*Browser, error) {
	var out struct {
		Browsers []*Browser `json:"browsers"`
	}
	if err := c.unary(ctx, "BrowserService", "ListBrowsers", struct{}{}, &out); err != nil {
		return nil, err
	}

	return out.Browsers, nil
}

// StopBrowser ends the browser. With saveProfile, its cookies and local storage are saved
// under that profile name first.
func (c *Client) StopBrowser(ctx context.Context, browserID, saveProfile string) (*Browser, error) {
	in := struct {
		BrowserID   string `json:"browserId"`
		SaveProfile string `json:"saveProfile,omitempty"`
	}{browserID, saveProfile}

	var out browserResponse
	if err := c.unary(ctx, "BrowserService", "StopBrowser", in, &out); err != nil {
		return nil, err
	}

	return out.get()
}

// CDPConnection is how to connect a CDP client (Playwright, Puppeteer) to a browser through
// agentbox's WebSocket proxy. URL carries no credential; Header carries the access token and
// must be sent with the WebSocket upgrade. Header is secret: do not log it. String and fmt
// verbs print it redacted.
type CDPConnection struct {
	// URL is wss://<agentbox>/v1/browsers/{browser_id}/cdp.
	URL string
	// Header holds "Authorization: Bearer <access token>" for the upgrade request.
	Header http.Header
	// ExpireTime is when the browser session itself ends.
	ExpireTime time.Time
}

// String implements fmt.Stringer without the header.
func (c CDPConnection) String() string {
	return fmt.Sprintf("agentbox.CDPConnection{URL: %s, Header: [redacted], ExpireTime: %s}",
		c.URL, c.ExpireTime.Format(time.RFC3339))
}

// GoString implements fmt.GoStringer without the header.
func (c CDPConnection) GoString() string { return c.String() }

// ConnectBrowser returns the CDP address of the browser (agentbox's proxy) and the header to
// authenticate the upgrade with. The token is fetched from the provider now; the connection,
// once open, does not depend on the token's lifetime.
func (c *Client) ConnectBrowser(ctx context.Context, browserID string) (*CDPConnection, error) {
	var out struct {
		CDPURL     string    `json:"cdpUrl"`
		ExpireTime time.Time `json:"expireTime"`
	}
	if err := c.unary(ctx, "BrowserService", "ConnectBrowser", map[string]string{"browserId": browserID}, &out); err != nil {
		return nil, err
	}

	auth, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}

	return &CDPConnection{
		URL:        out.CDPURL,
		Header:     http.Header{"Authorization": []string{auth}},
		ExpireTime: out.ExpireTime,
	}, nil
}

// CreateBrowserTicket issues a one-time CDP address for a client that cannot set an
// Authorization header. The returned URL is a bearer capability (see Ticket).
func (c *Client) CreateBrowserTicket(ctx context.Context, browserID string) (*Ticket, error) {
	var out ticketResponse
	if err := c.unary(ctx, "BrowserService", "CreateBrowserTicket", map[string]string{"browserId": browserID}, &out); err != nil {
		return nil, err
	}

	return &Ticket{URL: out.CDPURL, ExpireTime: out.ExpireTime}, nil
}

// LiveViewLink is a link to agentbox's view page for a browser. It is not a capability: the
// page asks the person to sign in and confirm before it shows the browser, and the Live View
// address itself never leaves that page. Show the link to the person who should watch.
type LiveViewLink struct {
	ViewPageURL string
	// ExpireTime is when the view request expires.
	ExpireTime time.Time
}

// RequestLiveView records a request to watch the browser and returns the view page link.
func (c *Client) RequestLiveView(ctx context.Context, browserID string) (*LiveViewLink, error) {
	var out struct {
		ViewPageURL string    `json:"viewPageUrl"`
		ExpireTime  time.Time `json:"expireTime"`
	}
	if err := c.unary(ctx, "BrowserService", "RequestLiveView", map[string]string{"browserId": browserID}, &out); err != nil {
		return nil, err
	}

	return &LiveViewLink{ViewPageURL: out.ViewPageURL, ExpireTime: out.ExpireTime}, nil
}
