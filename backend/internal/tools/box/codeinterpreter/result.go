package codeinterpreter

import (
	pathpkg "path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	actypes "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// result is the outcome of one tool call, merged from the result events of
// its response stream.
type result struct {
	// stdout, stderr, exitCode and seconds come from structuredContent,
	// which executions fill.
	stdout, stderr strings.Builder
	exitCode       int32
	seconds        float64
	isError        bool
	// text is the text content blocks: the same output for executions, and
	// the only text of file operations.
	text strings.Builder
	// files are the embedded resources of readFiles; entries the resource
	// links of listFiles.
	files   []box.File
	entries []box.FileInfo
}

// merge folds one result event into r.
func (r *result) merge(ev actypes.CodeInterpreterResult) {
	if aws.ToBool(ev.IsError) {
		r.isError = true
	}

	for i := range ev.Content {
		c := &ev.Content[i]

		switch {
		case c.Resource != nil:
			// readFiles returns each file as an embedded resource.
			f := box.File{Path: uriPath(aws.ToString(c.Resource.Uri))}
			if c.Resource.Text == nil && len(c.Resource.Blob) > 0 {
				f.Binary = true
				f.Data = c.Resource.Blob
			} else {
				f.Text = aws.ToString(c.Resource.Text)
			}

			r.files = append(r.files, f)
		case c.Uri != nil:
			// listFiles returns entries as resource links.
			r.entries = append(r.entries, entry(c))
		case c.Text != nil:
			r.text.WriteString(*c.Text)
		}
	}

	sc := ev.StructuredContent
	if sc == nil {
		return
	}

	r.stdout.WriteString(aws.ToString(sc.Stdout))
	r.stderr.WriteString(aws.ToString(sc.Stderr))

	if sc.ExitCode != nil {
		r.exitCode = *sc.ExitCode
	}

	if sc.ExecutionTime != nil {
		r.seconds = *sc.ExecutionTime
	}
}

// entry maps a resource link of listFiles to a directory entry.
//
// Measured against the live service (2026-12-16): a link has the entry's
// base name as name, "Directory" or "File" as description, a file URI of its
// path relative to the working directory, and no size.
func entry(c *actypes.ContentBlock) box.FileInfo {
	path := uriPath(aws.ToString(c.Uri))
	if path == "" {
		path = aws.ToString(c.Name)
	}

	return box.FileInfo{
		Path:      path,
		Directory: strings.EqualFold(strings.TrimSpace(aws.ToString(c.Description)), "directory"),
		Size:      aws.ToInt64(c.Size),
	}
}

// uriPath turns the file URI of a resource into a path. The interpreter
// writes a path relative to its working directory as "file:///<path>".
func uriPath(uri string) string {
	p, ok := strings.CutPrefix(uri, "file:///")
	if !ok {
		p = strings.TrimPrefix(uri, "file://")
	}

	if p == "" {
		return ""
	}

	return pathpkg.Clean(p)
}

// emit reports an execution: its output, then its exit.
//
// Two artifacts of how the interpreter runs things are removed (measured
// against the live service): commands run under a PTY, so lines end in CRLF;
// and a PTY has one output stream, so a command's output can arrive as
// stderr only, repeated in the text content, and a traceback likewise.
func (r *result) emit(emit func(box.Event), wall time.Duration) {
	out := r.stdout.String()
	if out == "" {
		out = r.text.String()
	}

	out = strings.ReplaceAll(out, "\r\n", "\n")

	errOut := strings.ReplaceAll(r.stderr.String(), "\r\n", "\n")
	if strings.TrimSpace(errOut) == strings.TrimSpace(out) {
		errOut = ""
	}

	if out != "" {
		emit(box.Event{Stdout: out})
	}

	if errOut != "" {
		emit(box.Event{Stderr: errOut})
	}

	exit := &box.Exit{Code: int(r.exitCode), Duration: wall}
	if r.seconds > 0 {
		// The SDK documents executionTime as milliseconds; the live
		// service reports seconds (measured 2026-12-16: 1.22 for a cell
		// that sleeps one second).
		exit.Duration = time.Duration(r.seconds * float64(time.Second))
	}

	if r.isError && r.exitCode == 0 {
		exit.Error = "the execution reported an error"
	}

	emit(box.Event{Exit: exit})
}

// failure is the error of a file operation that the interpreter ran and
// reported as failed, with the interpreter's own explanation.
func (r *result) failure(op string) error {
	if !r.isError {
		return nil
	}

	why := r.text.String()
	if strings.TrimSpace(why) == "" {
		why = r.stderr.String()
	}

	why = clip(strings.ReplaceAll(why, "\r\n", "\n"))
	if why == "" {
		why = "the interpreter reported an error"
	}

	return core.Invalid("%s failed: %s", op, why)
}

// listing returns the entries of a listFiles result. A result that only has
// text is read as one entry per line.
func (r *result) listing() []box.FileInfo {
	if len(r.entries) > 0 {
		return r.entries
	}

	var out []box.FileInfo

	for line := range strings.Lines(strings.ReplaceAll(r.text.String(), "\r\n", "\n")) {
		if name := strings.TrimSpace(line); name != "" {
			out = append(out, box.FileInfo{Path: strings.TrimSuffix(name, "/"), Directory: strings.HasSuffix(name, "/")})
		}
	}

	return out
}
