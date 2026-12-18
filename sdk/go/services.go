package agentbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// SearchRequest is one web search.
type SearchRequest struct {
	Query string `json:"query"`
	// MaxResults is 1 to 25; zero means the server default (10).
	MaxResults int `json:"maxResults,omitempty"`
	// IncludeDomains limits results to these domains (merged with the administrator's lists).
	IncludeDomains []string `json:"includeDomains,omitempty"`
	// ExcludeDomains drops results from these domains.
	ExcludeDomains []string `json:"excludeDomains,omitempty"`
	// PublishedAfter and PublishedBefore bound the publication time; zero means no bound.
	PublishedAfter  time.Time `json:"-"`
	PublishedBefore time.Time `json:"-"`
	// Country is the ISO 3166-1 alpha-2 country of the searcher, for example "US".
	Country string `json:"country,omitempty"`
}

// SearchResult is one web page. Every field is untrusted third-party content.
type SearchResult struct {
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	Text        string    `json:"text"`
	PublishTime time.Time `json:"publishTime"`
}

// Search runs one web search.
func (c *Client) Search(ctx context.Context, req SearchRequest) ([]SearchResult, error) {
	in := struct {
		SearchRequest
		PublishedAfter  *time.Time `json:"publishedAfter,omitempty"`
		PublishedBefore *time.Time `json:"publishedBefore,omitempty"`
	}{SearchRequest: req}
	if !req.PublishedAfter.IsZero() {
		t := req.PublishedAfter.UTC()
		in.PublishedAfter = &t
	}

	if !req.PublishedBefore.IsZero() {
		t := req.PublishedBefore.UTC()
		in.PublishedBefore = &t
	}

	var out struct {
		Results []SearchResult `json:"results"`
	}
	if err := c.unary(ctx, "SearchService", "Search", in, &out); err != nil {
		return nil, err
	}

	return out.Results, nil
}

// Agent is a managed agent an administrator defined.
type Agent struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ListAgents lists the agents the caller may invoke.
func (c *Client) ListAgents(ctx context.Context) ([]Agent, error) {
	var out struct {
		Agents []Agent `json:"agents"`
	}
	if err := c.unary(ctx, "AgentService", "ListAgents", struct{}{}, &out); err != nil {
		return nil, err
	}

	return out.Agents, nil
}

// EndConversation ends a conversation with an agent: the handle from the first event of
// InvokeAgent stops being valid, a turn still running on it is cancelled and the agent's
// session is stopped. It reports whether the session was stopped now; when it was not, the
// conversation is ended all the same and the session ends at its idle timeout. Call it when
// a conversation is done: an agent's session is otherwise kept until it has been idle for
// its timeout. Ending a conversation twice is not an error.
func (c *Client) EndConversation(ctx context.Context, name, conversation string) (sessionStopped bool, err error) {
	var out struct {
		SessionStopped bool `json:"sessionStopped"`
	}

	in := struct {
		Name         string `json:"name"`
		Conversation string `json:"conversation"`
	}{name, conversation}
	if err := c.unary(ctx, "AgentService", "EndConversation", in, &out); err != nil {
		return false, err
	}

	return out.SessionStopped, nil
}

// InvokeAgentRequest sends one message to an agent.
type InvokeAgentRequest struct {
	Message string `json:"message"`
	// Conversation continues an earlier conversation; empty starts a new one. A handle is
	// only valid for the caller that received it.
	Conversation string `json:"conversation,omitempty"`
}

// AgentEvent is one event of an agent's answer: exactly one field is set. The first event is
// Conversation, the last is Done. Text is untrusted content.
type AgentEvent struct {
	Conversation *string    `json:"conversation,omitempty"`
	Text         *string    `json:"text,omitempty"`
	Done         *AgentDone `json:"done,omitempty"`
}

// AgentDone ends an invocation.
type AgentDone struct {
	// StopReason is why the agent stopped, as reported by the harness.
	StopReason string `json:"stopReason"`
	// Error is set when the invocation failed.
	Error string `json:"error"`
}

// AgentReply is a whole answer, collected by AgentStream.Collect.
type AgentReply struct {
	Conversation string
	Text         string
	StopReason   string
	Error        string
}

// AgentStream is the stream of events of one invocation. Like executions, invocations are
// never retried by this SDK.
type AgentStream struct {
	s stream[AgentEvent]
}

// Next advances to the next event.
func (s *AgentStream) Next() bool { return s.s.next() }

// Event returns the current event.
func (s *AgentStream) Event() AgentEvent { return s.s.cur }

// Err returns the error that ended the stream, if any.
func (s *AgentStream) Err() error { return s.s.err }

// Close releases the connection.
func (s *AgentStream) Close() error { return s.s.f.close() }

// Collect reads the rest of the stream, closes it and returns the whole answer.
func (s *AgentStream) Collect() (*AgentReply, error) {
	defer s.Close()

	var (
		text strings.Builder
		r    AgentReply
		done bool
	)

	for s.Next() {
		e := s.Event()

		switch {
		case e.Conversation != nil:
			r.Conversation = *e.Conversation
		case e.Text != nil:
			text.WriteString(*e.Text)
		case e.Done != nil:
			done = true
			r.StopReason, r.Error = e.Done.StopReason, e.Done.Error
		}
	}

	r.Text = text.String()
	if err := s.Err(); err != nil {
		return &r, err
	}

	if !done {
		return &r, errIncomplete(nil)
	}

	return &r, nil
}

func decodeAgent(b []byte) (AgentEvent, error) {
	var e AgentEvent
	if err := json.Unmarshal(b, &e); err != nil {
		return AgentEvent{}, fmt.Errorf("agentbox: decode event: %w", err)
	}

	return e, nil
}

// InvokeAgent sends one message to the named agent and streams its answer.
func (c *Client) InvokeAgent(ctx context.Context, name string, req InvokeAgentRequest) (*AgentStream, error) {
	body, err := c.stream(ctx, "AgentService", "InvokeAgent", struct {
		Name string `json:"name"`
		InvokeAgentRequest
	}{name, req})
	if err != nil {
		return nil, err
	}

	return &AgentStream{s: stream[AgentEvent]{f: &frames{body: body}, decode: decodeAgent}}, nil
}

// Toolset is a named set of tools (AgentCore Gateway). Its tools are called over MCP at
// MCPPath on the agentbox deployment.
type Toolset struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	MCPPath     string `json:"mcpPath"`
}

// ListToolsets lists the toolsets the caller may use.
func (c *Client) ListToolsets(ctx context.Context) ([]Toolset, error) {
	var out struct {
		Toolsets []Toolset `json:"toolsets"`
	}
	if err := c.unary(ctx, "ToolsetService", "ListToolsets", struct{}{}, &out); err != nil {
		return nil, err
	}

	return out.Toolsets, nil
}
