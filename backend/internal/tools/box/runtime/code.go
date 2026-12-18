package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// ExecuteCode of a boxd environment: POST /code of the daemon (boxd 0.8.0,
// images/base/internal/boxd/code.go). The daemon keeps one interpreter per
// box, as the user of the box in its working directory, and runs the code of
// each call in it: what one call defines is there for the next, as in a Code
// Interpreter box. The code travels in the request and is never written to a
// file. The answer is a stream of lines: output as it is printed, then the
// exit.

// maxCodeLine is the largest line of the daemon's answer: an output chunk in
// base64 and its JSON.
const maxCodeLine = 1 << 20

type codeLine struct {
	Stdout []byte `json:"stdout"`
	Stderr []byte `json:"stderr"`
	Exit   *struct {
		Code      int    `json:"code"`
		Error     string `json:"error"`
		Restarted bool   `json:"restarted"`
	} `json:"exit"`
}

// code runs req in the interpreter session of the box. The execution is
// sent once and never replayed.
func (d *daemon) code(
	ctx context.Context, command []string, timeout time.Duration, req box.CodeRequest, emit func(box.Event),
) error {
	body, err := json.Marshal(map[string]any{
		"language":       req.Language,
		"command":        command,
		"code":           req.Code,
		"clearContext":   req.ClearContext,
		"timeoutSeconds": int(timeout / time.Second),
	})
	if err != nil {
		return core.Internal(err)
	}

	begin := time.Now()

	resp, err := d.do(ctx, http.MethodPost, "/code", nil,
		http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(body))
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return codeRefusal(resp)
	}

	unknown := func(cause error) error {
		return core.Unavailable("the connection to the box ended; the result of the code is not known", 0, cause)
	}

	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 64<<10), maxCodeLine)

	var out, errOut textStream

	for lines.Scan() {
		var line codeLine

		err = json.Unmarshal(lines.Bytes(), &line)
		if err != nil {
			return unknown(err)
		}

		if s := out.add(line.Stdout); s != "" {
			emit(box.Event{Stdout: s})
		}

		if s := errOut.add(line.Stderr); s != "" {
			emit(box.Event{Stderr: s})
		}

		if line.Exit == nil {
			continue
		}

		if s := out.rest(); s != "" {
			emit(box.Event{Stdout: s})
		}

		if s := errOut.rest(); s != "" {
			emit(box.Event{Stderr: s})
		}

		emit(box.Event{Exit: &box.Exit{Code: line.Exit.Code, Error: line.Exit.Error, Duration: time.Since(begin)}})

		return nil
	}

	err = lines.Err()
	if err == nil {
		err = errors.New("runtime: daemon ended the answer without an exit")
	}

	return unknown(err)
}

// codeRefusal is the daemon's answer to code it did not run.
func codeRefusal(resp *http.Response) error {
	var body struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	}

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = json.Unmarshal(raw, &body)

	word, _ := body.Code.(string)

	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		// A daemon older than 0.8.0 has no /code.
		return core.Unsupported("interpreter_not_available: the image of this environment has no interpreter session")
	case resp.StatusCode == http.StatusUnprocessableEntity && word != "":
		return core.Unsupported("%s: %s", word, body.Message)
	case resp.StatusCode == http.StatusBadRequest:
		return core.Invalid("the code was refused: %s", body.Message)
	}

	return core.Internal(fmt.Errorf("runtime: daemon code: status %d", resp.StatusCode))
}

// textStream turns the chunks of one output stream into text. A chunk may
// end in the middle of a character: its bytes wait for the next chunk.
// Bytes that are no text at all become U+FFFD.
type textStream struct {
	held []byte
}

func (t *textStream) add(chunk []byte) string {
	if len(chunk) == 0 {
		return ""
	}

	data := append(t.held, chunk...)
	t.held = nil

	// At most the last three bytes can be the beginning of a character.
	for cut := len(data) - 1; cut >= 0 && cut >= len(data)-utf8.UTFMax+1; cut-- {
		if utf8.RuneStart(data[cut]) {
			if !utf8.FullRune(data[cut:]) {
				t.held = bytes.Clone(data[cut:])
				data = data[:cut]
			}

			break
		}
	}

	return string(bytes.ToValidUTF8(data, []byte("\uFFFD")))
}

func (t *textStream) rest() string {
	s := string(bytes.ToValidUTF8(t.held, []byte("\uFFFD")))
	t.held = nil

	return s
}
