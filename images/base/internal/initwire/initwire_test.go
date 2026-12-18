package initwire_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// valid is a request that asks for a mount.
func valid() map[string]any {
	return map[string]any{
		"op": "init", "session": "session-0123456789",
		"workspace": map[string]any{
			"type": "efs", "fileSystem": "fs-0123456789abcdef0", "accessPoint": "fsap-0123456789abcdef0",
			"region": "us-west-2",
			"credentials": map[string]any{
				"accessKeyId": "ASIAEXAMPLEEXAMPLE00", "secretAccessKey": strings.Repeat("s", 40),
				"sessionToken": strings.Repeat("t", 200), "expiration": "2026-12-18T02:30:00Z",
			},
		},
	}
}

func encode(t *testing.T, m map[string]any) []byte {
	t.Helper()

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func TestDecodeAccepts(t *testing.T) {
	t.Parallel()

	req, err := initwire.Decode(encode(t, valid()))
	if err != nil {
		t.Fatalf("a valid request: %v", err)
	}

	if req.Workspace.AccessPoint != "fsap-0123456789abcdef0" || req.Workspace.Credentials.AccessKeyID == "" {
		t.Fatalf("decoded %+v", req.Workspace)
	}

	for _, raw := range []string{
		`{"op":"init","session":"s"}`,
		`{"op":"warmup"}`,
	} {
		if _, err = initwire.Decode([]byte(raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// TestDecodeRefuses: every request that is not exactly what the contract
// allows is refused before anything is done with it. In particular a request
// cannot name a target, an option or a command: there is no such field, and
// an unknown field is an error.
func TestDecodeRefuses(t *testing.T) {
	t.Parallel()

	ws := func(m map[string]any) map[string]any { return m["workspace"].(map[string]any) }          //nolint:forcetypeassert // test data
	creds := func(m map[string]any) map[string]any { return ws(m)["credentials"].(map[string]any) } //nolint:forcetypeassert // test data
	set := func(at func(map[string]any) map[string]any, k string, v any) func(map[string]any) {     //nolint:gocritic // test table
		return func(m map[string]any) { at(m)[k] = v }
	}
	top := func(m map[string]any) map[string]any { return m }

	cases := map[string]func(map[string]any){
		"a target":                    set(ws, "target", "/etc"),
		"a mount path":                set(ws, "mountPath", "/workspace"),
		"options":                     set(ws, "options", "rw,suid"),
		"a command":                   set(top, "command", "id"),
		"an unknown top-level field":  set(top, "path", "/x"),
		"an unknown credential field": set(creds, "profile", "x"),
		"another type":                set(ws, "type", "nfs"),
		"s3files":                     set(ws, "type", "s3files"),
		"no type":                     set(ws, "type", ""),
		"file system with an option":  set(ws, "fileSystem", "fs-0123456789abcdef0,ro"),
		"file system as a host":       set(ws, "fileSystem", "10.0.0.1"),
		"file system with a path":     set(ws, "fileSystem", "fs-0123456789abcdef0:/other"),
		"upper-case file system":      set(ws, "fileSystem", "fs-0123456789ABCDEF0"),
		"access point with an option": set(ws, "accessPoint", "fsap-0123456789abcdef0,rw"),
		"access point with a space":   set(ws, "accessPoint", "fsap-0123456789abcdef0 -o x"),
		"access point as an ARN":      set(ws, "accessPoint", "arn:aws:elasticfilesystem:us-west-2:1:access-point/fsap-0123456789abcdef0"),
		"no access point":             set(ws, "accessPoint", ""),
		"region with an option":       set(ws, "region", "us-west-2,x=y"),
		"region with a newline":       set(ws, "region", "us-west-2\n"),
		"no region":                   set(ws, "region", ""),
		"no credentials":              set(ws, "credentials", nil),
		"key id with a newline":       set(creds, "accessKeyId", "ASIAEXAMPLEEXAMPLE00\n[default]"),
		"lower-case key id":           set(creds, "accessKeyId", "asiaexampleexample00"),
		"secret with a newline":       set(creds, "secretAccessKey", strings.Repeat("s", 40)+"\naws_x=y"),
		"secret with a section":       set(creds, "secretAccessKey", "[default]"+strings.Repeat("s", 40)),
		"no session token":            set(creds, "sessionToken", ""),
		"token with a space":          set(creds, "sessionToken", strings.Repeat("t", 100)+" x"),
		"token too long":              set(creds, "sessionToken", strings.Repeat("t", 9000)),
		"expiration that is no time":  set(creds, "expiration", "tomorrow"),
		"refresh key too short":       set(ws, "refreshKey", "short"),
		"refresh key with a quote":    set(ws, "refreshKey", strings.Repeat("k", 40)+`"`),
		"no session":                  set(top, "session", ""),
		"session with a newline":      set(top, "session", "a\nb"),
		"another operation":           set(top, "op", "mount"),
		"no operation":                set(top, "op", ""),
		"refresh without a key":       set(top, "op", "refresh"),
		"warmup with arguments":       set(top, "op", "warmup"),
	}

	for name, change := range cases {
		m := valid()
		change(m)

		_, err := initwire.Decode(encode(t, m))

		var e *initwire.Error
		if !errors.As(err, &e) || e.Code != initwire.CodeInvalid {
			t.Errorf("%s: got %v, want %s", name, err, initwire.CodeInvalid)
		}
	}

	for name, raw := range map[string]string{
		"empty":         "",
		"not JSON":      "mount /dev/sda /workspace",
		"an array":      `[]`,
		"trailing data": string(encode(t, valid())) + `{"op":"init","session":"x"}`,
		"too large":     `{"op":"init","session":"` + strings.Repeat("a", initwire.MaxMessage) + `"}`,
	} {
		if _, err := initwire.Decode([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRefreshNeedsAKey(t *testing.T) {
	t.Parallel()

	m := valid()
	m["op"] = "refresh"
	m["workspace"].(map[string]any)["refreshKey"] = strings.Repeat("k", 40) //nolint:forcetypeassert // test data

	if _, err := initwire.Decode(encode(t, m)); err != nil {
		t.Fatalf("refresh with a key: %v", err)
	}
}

func TestSameIgnoresCredentials(t *testing.T) {
	t.Parallel()

	a := &initwire.Workspace{Type: "efs", FileSystem: "fs-1", AccessPoint: "fsap-1", Region: "r"}
	b := *a
	b.Credentials = &initwire.Credentials{AccessKeyID: "x"}
	b.RefreshKey = "k"

	if !a.Same(&b) {
		t.Error("the same mount with other credentials is not the same")
	}

	b.AccessPoint = "fsap-2"
	if a.Same(&b) || a.Same(nil) {
		t.Error("another access point, or none, is the same")
	}
}

func TestWipe(t *testing.T) {
	t.Parallel()

	b := []byte("secret")
	initwire.Wipe(b)

	if string(b) != "\x00\x00\x00\x00\x00\x00" {
		t.Errorf("not wiped: %q", b)
	}
}
