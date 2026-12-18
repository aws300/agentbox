package core

import (
	"context"
	"encoding/json"
)

// Binding narrows an MCP endpoint. /mcp is unbound; /mcp/boxes/{box_id} is
// bound to one box, which removes box selection from the model's hands.
type Binding struct {
	// BoxID is the box of a bound endpoint, or "".
	BoxID string
}

// Tool is one MCP tool. Its description and schema are static: they never
// change with a result.
type Tool struct {
	Name        string
	Title       string
	Description string
	// InputSchema is a JSON Schema object. It has no identity property.
	InputSchema json.RawMessage
	// ReadOnly and Destructive are MCP annotations.
	ReadOnly    bool
	Destructive bool
	// Call runs the tool for the principal in ctx. It performs the full
	// authorization again; being listed is not being allowed.
	Call func(ctx context.Context, args json.RawMessage) (*ToolResult, error)
}

// ToolResult is what a tool returns to a model.
//
// It is text a model reads, so it must never contain a Live View address, a
// ticket, a presigned address or a credential.
type ToolResult struct {
	// Text is the human-readable result.
	Text string
	// Structured is an optional JSON-serialisable object with the same facts.
	Structured any
	// IsError marks a tool-level failure the model may react to.
	IsError bool
	// Untrusted marks content that came from outside (a web page, a search
	// result, a command's output). The MCP entrance labels it.
	Untrusted bool
	// Images are pictures the model is to see beside the text, such as a
	// screenshot of a box's desktop. What a picture shows comes from
	// outside: a result with images is labelled like untrusted content.
	Images []Image
}

// Image is one picture of a tool result.
type Image struct {
	// MediaType is the IANA media type, for example "image/png".
	MediaType string
	Data      []byte
}

// ToolProvider is implemented by each capability. Tools returns the tools the
// principal may see on an endpoint with this binding, already filtered by
// scope, policy and binding.
type ToolProvider interface {
	Tools(ctx context.Context, p *Principal, bind Binding) []Tool
}
