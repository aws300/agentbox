package agentbox

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration that encodes as a protobuf JSON duration ("1.5s").
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatFloat(time.Duration(d).Seconds(), 'f', -1, 64) + "s")
}

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("agentbox: duration: %w", err)
	}

	v, err := time.ParseDuration(s)
	if err != nil || !strings.HasSuffix(s, "s") {
		return fmt.Errorf("agentbox: invalid duration %q", s)
	}

	*d = Duration(v)

	return nil
}

// int64String is a protobuf JSON int64, which is a string on the wire (a number is accepted).
type int64String int64

func (n *int64String) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)

	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("agentbox: invalid int64 %s", b)
	}

	*n = int64String(v)

	return nil
}

// enumName reads a protobuf JSON enum, which is a name, or a number on some encoders.
func enumName(b []byte, names []string) (string, error) {
	var s string
	if json.Unmarshal(b, &s) == nil {
		return s, nil
	}

	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return "", fmt.Errorf("agentbox: invalid enum %s", b)
	}

	if n >= 0 && n < len(names) {
		return names[n], nil
	}

	return strconv.Itoa(n), nil
}

// State is the lifecycle state of a box or a browser.
type State string

// States. The server sends BOX_STATE_* or BROWSER_STATE_*; the client strips the prefix.
const (
	StateUnspecified State = ""
	StateCreating    State = "CREATING"
	StateReady       State = "READY"
	StateStopping    State = "STOPPING"
	StateStopped     State = "STOPPED"
)

var stateNames = []string{"", "CREATING", "READY", "STOPPING", "STOPPED"}

// UnmarshalJSON implements json.Unmarshaler.
func (s *State) UnmarshalJSON(b []byte) error {
	v, err := enumName(b, stateNames)
	if err != nil {
		return err
	}

	v = strings.TrimPrefix(strings.TrimPrefix(v, "BOX_STATE_"), "BROWSER_STATE_")
	if v == "UNSPECIFIED" {
		v = ""
	}

	*s = State(v)

	return nil
}

// Language is the language of code run by ExecuteCode.
type Language string

// Languages.
const (
	Python     Language = "LANGUAGE_PYTHON"
	JavaScript Language = "LANGUAGE_JAVASCRIPT"
	TypeScript Language = "LANGUAGE_TYPESCRIPT"
)

// Control says who drives a browser.
type Control string

// Controls.
const (
	ControlUnspecified Control = ""
	// ControlAgent: an agent drives the browser over CDP.
	ControlAgent Control = "AGENT"
	// ControlHuman: a person took over through Live View; CDP connections are refused.
	ControlHuman Control = "HUMAN"
)

var controlNames = []string{"", "AGENT", "HUMAN"}

// UnmarshalJSON implements json.Unmarshaler.
func (c *Control) UnmarshalJSON(b []byte) error {
	v, err := enumName(b, controlNames)
	if err != nil {
		return err
	}

	v = strings.TrimPrefix(v, "BROWSER_CONTROL_")
	if v == "UNSPECIFIED" {
		v = ""
	}

	*c = Control(v)

	return nil
}

// Ticket is a one-time address for a WebSocket client that cannot set an Authorization header.
// The URL carries the ticket: it is a bearer capability, valid once and for at most 60 seconds.
// Hand it straight to the client that connects; do not log it or show it to a model.
// String and fmt verbs print it redacted.
type Ticket struct {
	URL        string
	ExpireTime time.Time
}

// String implements fmt.Stringer without the URL.
func (t Ticket) String() string {
	return "agentbox.Ticket{URL: [redacted], ExpireTime: " + t.ExpireTime.Format(time.RFC3339) + "}"
}

// GoString implements fmt.GoStringer without the URL.
func (t Ticket) GoString() string { return t.String() }
