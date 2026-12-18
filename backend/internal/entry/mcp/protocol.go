package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// modernVersion is the first protocol version without a handshake: every
// request states its version in _meta. Versions are dates and compare as
// strings.
//
// UNVERIFIED (architecture §12 item 12): whether third-party clients (Codex,
// Grok Build) speak 2026-07-28 has not been tested. The go-sdk client v1.9.0
// does (sdk_test.go). The fallback stays possible without code: an operator
// adds an older version to server.mcp.protocol_versions.
const modernVersion = "2026-07-28"

// assumedVersion is the version of a request that states none, as the
// revisions before 2026-07-28 define.
const assumedVersion = "2025-03-26"

// JSON-RPC and MCP error codes. -32020 and -32022 are defined by MCP
// 2026-07-28; -32001 and -32003 are this server's, in the range JSON-RPC
// leaves to implementations.
const (
	codeParseError         = -32700
	codeInvalidRequest     = -32600
	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeInternal           = -32603
	codeUnauthenticated    = -32001
	codeForbidden          = -32003
	codeHeaderMismatch     = -32020
	codeUnsupportedVersion = -32022
)

// Methods served.
const (
	methodInitialize = "initialize"
	methodPing       = "ping"
	methodDiscover   = "server/discover"
	methodToolsList  = "tools/list"
	methodToolsCall  = "tools/call"
)

// Keys of _meta defined by MCP 2026-07-28.
const (
	metaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo         = "io.modelcontextprotocol/serverInfo"
)

// metaUntrusted marks a tool result whose content came from outside.
const metaUntrusted = "agentbox/untrusted"

// Header names.
const (
	headerProtocolVersion = "Mcp-Protocol-Version"
	headerMethod          = "Mcp-Method"
	headerName            = "Mcp-Name"
)

// request is one JSON-RPC request or notification.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// isNotification reports whether the message has no id.
func (r *request) isNotification() bool { return len(r.ID) == 0 }

// validID reports whether the id is a string or a number.
func (r *request) validID() bool {
	id := bytes.TrimSpace(r.ID)
	if len(id) == 0 {
		return false
	}

	return id[0] == '"' || id[0] == '-' || (id[0] >= '0' && id[0] <= '9')
}

// rpcError is the error member of a JSON-RPC response.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// nullID is the id of a response to a request whose id could not be read.
var nullID = json.RawMessage("null")

// paramsMeta is the part of params every method shares.
type paramsMeta struct {
	Meta map[string]json.RawMessage `json:"_meta"`
}

// callParams are the params of tools/call.
type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// initializeParams are the params of initialize this server reads.
type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

// toolWire is one tool of a tools/list result.
type toolWire struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations annotationsWire `json:"annotations"`
}

// annotationsWire are the tool annotations. Both hints are always written:
// their defaults in MCP are the unsafe ones.
type annotationsWire struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
}

// contentWire is one content block of a tool result.
type contentWire struct {
	Type string `json:"type"`
	Text string `json:"text"`
	// Data and MimeType are those of an image block: the picture in
	// base64 and its media type.
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// MarshalJSON writes a text block with its text, also when that is empty,
// and an image block without one.
func (c contentWire) MarshalJSON() ([]byte, error) {
	if c.Type == contentImage {
		return json.Marshal(struct { //nolint:wrapcheck // the encoder's own error
			Type     string `json:"type"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		}{c.Type, c.Data, c.MimeType})
	}

	return json.Marshal(struct { //nolint:wrapcheck // the encoder's own error
		Type string `json:"type"`
		Text string `json:"text"`
	}{c.Type, c.Text})
}

// contentImage is the type of an image content block.
const contentImage = "image"

// callResultWire is a tools/call result.
type callResultWire struct {
	ResultType        string          `json:"resultType,omitempty"`
	Content           []contentWire   `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
	Meta              map[string]any  `json:"_meta,omitempty"`
}

// dialect is the protocol revision one request is served under.
type dialect struct {
	version string
	// modern: 2026-07-28 or later, no handshake.
	modern bool
}

// status is the HTTP status of a JSON-RPC error under the dialect. 2026-07-28
// gives protocol errors a status; before it a 404 means an ended session and
// the same errors travel in a 200.
func (d dialect) status(code int) int {
	switch code {
	case codeUnsupportedVersion, codeHeaderMismatch, codeParseError, codeInvalidRequest:
		return http.StatusBadRequest
	case codeMethodNotFound:
		if d.modern {
			return http.StatusNotFound
		}
	case codeInvalidParams:
		if d.modern {
			return http.StatusBadRequest
		}
	}

	return http.StatusOK
}

// stamp adds the members 2026-07-28 requires on a result.
func (d dialect) stamp(result map[string]any) map[string]any {
	if d.modern {
		result["resultType"] = "complete"
	}

	return result
}

// stampCacheable adds the cache hints 2026-07-28 requires on discover and
// list results. What a principal may see is the principal's: private, and not
// to be reused without asking again.
func (d dialect) stampCacheable(result map[string]any) map[string]any {
	if d.modern {
		result["ttlMs"] = 0
		result["cacheScope"] = "private"
	}

	return d.stamp(result)
}

// protoError is a refusal decided by the protocol gate.
type protoError struct {
	code int
	msg  string
	data any
}

// versions is the accepted protocol versions, newest first.
type versions []string

func (v versions) has(version string) bool {
	for _, x := range v {
		if x == version {
			return true
		}
	}

	return false
}

// newestLegacy returns the newest accepted version before 2026-07-28.
func (v versions) newestLegacy() (string, bool) {
	for _, x := range v {
		if x < modernVersion {
			return x, true
		}
	}

	return "", false
}

func (v versions) hasModern() bool { return len(v) > 0 && v[0] >= modernVersion }

func (v versions) unsupported(requested string) *protoError {
	return &protoError{
		code: codeUnsupportedVersion,
		msg:  "unsupported protocol version; this server accepts " + strings.Join(v, ", "),
		data: map[string]any{"supported": []string(v), "requested": requested},
	}
}

// resolve decides the dialect of a call from its body and headers, or refuses
// it. Nothing is remembered: the next request is resolved again.
func (v versions) resolve(req *request, header http.Header) (dialect, *protoError) {
	if req.Method == methodInitialize {
		return v.resolveInitialize(req)
	}

	var pm paramsMeta
	if len(req.Params) > 0 {
		// A params that is not an object is refused by the method; here it
		// only means there is no _meta.
		_ = json.Unmarshal(req.Params, &pm)
	}

	var metaVersion string
	if raw, ok := pm.Meta[metaProtocolVersion]; ok {
		_ = json.Unmarshal(raw, &metaVersion)
	}

	headerVersion := header.Get(headerProtocolVersion)

	if metaVersion == "" {
		return v.resolveLegacy(headerVersion)
	}

	if metaVersion < modernVersion || !v.has(metaVersion) {
		return dialect{modern: true}, v.unsupported(metaVersion)
	}

	d := dialect{version: metaVersion, modern: true}

	if headerVersion == "" {
		return d, &protoError{code: codeHeaderMismatch, msg: headerProtocolVersion + " header is required"}
	}

	if headerVersion != metaVersion {
		return d, &protoError{
			code: codeHeaderMismatch,
			msg:  headerProtocolVersion + " header does not match _meta." + metaProtocolVersion,
		}
	}

	if caps := bytes.TrimSpace(pm.Meta[metaClientCapabilities]); len(caps) == 0 || caps[0] != '{' {
		return d, &protoError{code: codeInvalidParams, msg: "missing or invalid _meta field " + metaClientCapabilities}
	}

	return d, checkMethodHeaders(req, header)
}

// resolveInitialize negotiates the version of the older handshake.
func (v versions) resolveInitialize(req *request) (dialect, *protoError) {
	var p initializeParams
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &p)
	}

	newest, ok := v.newestLegacy()
	if !ok {
		// Only handshake-free versions are accepted. The 400 with the list
		// is what a client of an older revision can act on.
		return dialect{modern: true}, v.unsupported(p.ProtocolVersion)
	}

	if p.ProtocolVersion < modernVersion && v.has(p.ProtocolVersion) {
		return dialect{version: p.ProtocolVersion}, nil
	}

	// The handshake lets a server answer with another version it supports;
	// the client then decides whether it can speak it.
	return dialect{version: newest}, nil
}

// resolveLegacy resolves a request without _meta from its version header.
func (v versions) resolveLegacy(headerVersion string) (dialect, *protoError) {
	version := headerVersion
	if version == "" {
		version = assumedVersion
	}

	if version >= modernVersion {
		d := dialect{version: version, modern: true}
		if !v.has(version) {
			return d, v.unsupported(version)
		}

		return d, &protoError{code: codeInvalidParams, msg: "missing or invalid _meta field " + metaProtocolVersion}
	}

	if !v.has(version) {
		// Answer in the dialect the server prefers, so the status is the one
		// its newest revision defines.
		return dialect{modern: v.hasModern()}, v.unsupported(headerVersion)
	}

	return dialect{version: version}, nil
}

// checkMethodHeaders checks the headers of 2026-07-28 that repeat the body, so
// that a gateway routing on them and this server never see different requests.
func checkMethodHeaders(req *request, header http.Header) *protoError {
	method := header.Get(headerMethod)
	if method == "" {
		return &protoError{code: codeHeaderMismatch, msg: headerMethod + " header is required"}
	}

	if method != req.Method {
		return &protoError{code: codeHeaderMismatch, msg: headerMethod + " header does not match the method in the body"}
	}

	if req.Method != methodToolsCall {
		return nil
	}

	var p callParams
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &p)
	}

	raw := header.Get(headerName)
	if raw == "" {
		return &protoError{code: codeHeaderMismatch, msg: headerName + " header is required for " + methodToolsCall}
	}

	name, ok := decodeHeaderValue(raw)
	if !ok || name != p.Name {
		return &protoError{code: codeHeaderMismatch, msg: headerName + " header does not match the name in the body"}
	}

	return nil
}

// decodeHeaderValue unwraps the =?base64?...?= form a client uses for a value
// that cannot travel as a plain header. It reports false for a wrapped value
// that is not base64.
func decodeHeaderValue(v string) (string, bool) {
	enc, ok := strings.CutPrefix(v, "=?base64?")
	if !ok {
		return v, true
	}

	enc, ok = strings.CutSuffix(enc, "?=")
	if !ok {
		return v, true
	}

	dec, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", false
	}

	return string(dec), true
}
