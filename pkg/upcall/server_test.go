/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package upcall

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/upcall/protocol"
)

// recordingScript stands in for a binary the server runs. It saves the
// arguments and the environment it was started with next to itself.
const recordingScript = `#!/bin/sh
cat "/proc/$$/environ" > "$0.environ"
printf '%s\n' "$@" > "$0.args"
echo "fake stdout"
echo "fake stderr" >&2
exit 3
`

const hangingScript = `#!/bin/sh
exec sleep 30
`

const selfKillingScript = `#!/bin/sh
kill -KILL $$
`

func setParamRequest(name, value string) protocol.Request {
	return protocol.Request{
		Action:   protocol.ActionSetParam,
		SetParam: &protocol.SetParamRequest{Name: name, Value: value},
	}
}

func iamUpcallRequest(args ...string) protocol.Request {
	return protocol.Request{
		Action:    protocol.ActionIamUpcall,
		IamUpcall: &protocol.IamUpcallRequest{Args: args},
	}
}

func TestIsAllowedParam(t *testing.T) {
	t.Parallel()

	allowed := []string{
		"osc.*.max_dirty_mb",
		"osc.lustre-OST0000-osc-ffff8801.import",
		"mdc.*.max_rpcs_in_flight",
		"mdc.lustre-MDT0000-mdc-ffff8801.import",
		"llite.*.max_read_ahead_mb",
		"llite.lustre-ffff8801.statahead_max",
		"ldlm.namespaces.*.lru_size",
		"ldlm.namespaces.*mdc*.lru_max_age",
		"ldlm.dump_granted_max",
	}
	for _, name := range allowed {
		if !isAllowedParam(name) {
			t.Errorf("isAllowedParam(%q) = false, want true", name)
		}
	}

	refused := []struct {
		reason string
		name   string
	}{
		{"subsystem that is not allowed", "mdt.*.identity_upcall"},
		{"subsystem that is not allowed", "ptlrpc.lsvcgss.upcall"},
		{"subsystem that is not allowed", "sptlrpc.gssiam.gssiam_upcall"},
		{"subsystem that is not allowed", "lov.*.qos_threshold_rr"},
		{"no subsystem", "debug"},
		{"no subsystem", "jobid_var"},
		{"subsystem alone", "osc"},
		{"subsystem with a trailing dot", "osc."},
		{"name that only starts like a subsystem", "oscx.*.max_dirty_mb"},
		{"empty last component", "osc.*."},
		{"empty middle component", "osc..max_dirty_mb"},
		{"upcall keyword", "osc.*.upcall"},
		{"upcall keyword in a middle component", "llite.Upcall.max_read_ahead_mb"},
		{"wildcard in the last component", "osc.*.up*all"},
		{"wildcard in the last component", "osc.*.up?all"},
		{"wildcard in the last component", "osc.*.up[c]all"},
		{"wildcard in the last component", "osc.*.*"},
		{"backslash", "osc.*.up\\call"},
		{"brace pattern in the last component", "osc.*.up{c,c}all"},
		{"brace pattern in a middle component", "osc.{a,b}.max_dirty_mb"},
		{"question mark in a middle component", "osc.lustre-OST000?-osc.max_dirty_mb"},
		{"bracket in a middle component", "osc.lustre-OST000[0-9].max_dirty_mb"},
		{"comma", "osc.a,b.max_dirty_mb"},
		{"at sign", "ldlm.namespaces.MGC10.0.0.1@tcp.lru_size"},
		{"slash", "osc.a/b.max_dirty_mb"},
		{"equals sign", "osc.*.max_dirty_mb=32"},
		{"trailing space", "osc.*.max_dirty_mb "},
		{"leading space", " osc.*.max_dirty_mb"},
		{"trailing newline", "osc.*.max_dirty_mb\n"},
		{"control character", "osc.*.max_dirty\x01mb"},
		{"upper case in the last component", "osc.*.Max_dirty_mb"},
		{"option instead of a name", "-P"},
		{"empty name", ""},
	}
	for _, tt := range refused {
		if isAllowedParam(tt.name) {
			t.Errorf("isAllowedParam(%q) = true, want false: %s", tt.name, tt.reason)
		}
	}
}

func TestBuildCommand(t *testing.T) {
	t.Parallel()

	const (
		badName  = "unauthorized lctl parameter key"
		badValue = "whitespace or control character"
	)

	tests := []struct {
		name       string
		req        protocol.Request
		wantBinary string
		wantArgs   []string
		// errSub is part of the expected error. It is empty when the request is allowed.
		errSub string
	}{
		{
			name:       "set_param becomes one name=value argument",
			req:        setParamRequest("osc.*.max_dirty_mb", "32"),
			wantBinary: lctlPath,
			wantArgs:   []string{"set_param", "osc.*.max_dirty_mb=32"},
		},
		{
			name:       "set_param keeps an equals sign in the value",
			req:        setParamRequest("osc.lustre-OST0000-osc-ffff8801.import", "connection=10.0.0.1@tcp::1"),
			wantBinary: lctlPath,
			wantArgs:   []string{"set_param", "osc.lustre-OST0000-osc-ffff8801.import=connection=10.0.0.1@tcp::1"},
		},
		{
			name:       "set_param passes an empty value on to lctl",
			req:        setParamRequest("osc.*.max_dirty_mb", ""),
			wantBinary: lctlPath,
			wantArgs:   []string{"set_param", "osc.*.max_dirty_mb="},
		},
		{
			name:       "iam_upcall passes its arguments unchanged",
			req:        iamUpcallRequest("-o", "user"),
			wantBinary: iamUpcallPath,
			wantArgs:   []string{"-o", "user"},
		},
		{
			name:       "iam_upcall without arguments",
			req:        iamUpcallRequest(),
			wantBinary: iamUpcallPath,
			wantArgs:   nil,
		},
		{
			name:   "no action",
			req:    protocol.Request{},
			errSub: "unauthorized action",
		},
		{
			name:   "unknown action",
			req:    protocol.Request{Action: "exec"},
			errSub: "unauthorized action",
		},
		{
			name:   "set_param without its payload",
			req:    protocol.Request{Action: protocol.ActionSetParam},
			errSub: "missing setParam payload",
		},
		{
			name: "set_param with an iamUpcall payload as well",
			req: protocol.Request{
				Action:    protocol.ActionSetParam,
				SetParam:  &protocol.SetParamRequest{Name: "osc.*.max_dirty_mb", Value: "32"},
				IamUpcall: &protocol.IamUpcallRequest{Args: []string{"arg1"}},
			},
			errSub: "unexpected iamUpcall payload",
		},
		{
			name:   "iam_upcall without its payload",
			req:    protocol.Request{Action: protocol.ActionIamUpcall},
			errSub: "missing iamUpcall payload",
		},
		{
			name: "iam_upcall with a setParam payload as well",
			req: protocol.Request{
				Action:    protocol.ActionIamUpcall,
				SetParam:  &protocol.SetParamRequest{Name: "osc.*.max_dirty_mb", Value: "32"},
				IamUpcall: &protocol.IamUpcallRequest{Args: []string{"arg1"}},
			},
			errSub: "unexpected setParam payload",
		},
		{
			name:   "set_param with a name that is not allowed",
			req:    setParamRequest("ptlrpc.lsvcgss.upcall", "/tmp/evil"),
			errSub: badName,
		},
		{
			name:   "set_param with spaces in the value",
			req:    setParamRequest("llite.*.pcc", "add /mnt/cache rwid=1"),
			errSub: badValue,
		},
		{
			name:   "set_param with a tab in the value",
			req:    setParamRequest("osc.*.max_dirty_mb", "32\t64"),
			errSub: badValue,
		},
		{
			name:   "set_param with a newline in the value",
			req:    setParamRequest("osc.*.max_dirty_mb", "32\n"),
			errSub: badValue,
		},
		{
			name:   "set_param with a NUL byte in the value",
			req:    setParamRequest("osc.*.max_dirty_mb", "32\x00"),
			errSub: badValue,
		},
		{
			name:   "iam_upcall with a NUL byte in an argument",
			req:    iamUpcallRequest("arg1\x00"),
			errSub: "invalid NUL byte",
		},
	}

	s := newServer()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			binary, args, err := s.buildCommand(tt.req)
			if tt.errSub != "" {
				if err == nil {
					t.Fatalf("buildCommand() = %s %q, want an error containing %q", binary, args, tt.errSub)
				}
				if !strings.Contains(err.Error(), tt.errSub) {
					t.Errorf("buildCommand() error = %q, want it to contain %q", err, tt.errSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildCommand() unexpected error: %v", err)
			}
			if binary != tt.wantBinary {
				t.Errorf("buildCommand() binary = %q, want %q", binary, tt.wantBinary)
			}
			if !slices.Equal(args, tt.wantArgs) {
				t.Errorf("buildCommand() args = %q, want %q", args, tt.wantArgs)
			}
		})
	}
}

// writeScript creates an executable script in its own temporary directory.
func writeScript(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatalf("failed to write script %s: %v", path, err)
	}
	return path
}

// serve runs s on a temporary Unix socket and returns the socket path.
func serve(t *testing.T, s *server) string {
	t.Helper()
	// t.TempDir() can be too long for a Unix socket path, so use a short directory name.
	dir, err := os.MkdirTemp("", "upcall-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "ipc.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("failed to listen on test socket: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.handleConnection(context.Background(), conn)
		}
	}()
	return sock
}

// roundTrip sends payload as JSON, or nothing when payload is nil, and returns the server's response.
func roundTrip(t *testing.T, sock string, payload any, timeout time.Duration) protocol.Response {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("failed to dial test socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if payload != nil {
		if err := json.NewEncoder(conn).Encode(payload); err != nil {
			t.Fatalf("failed to send request: %v", err)
		}
	}
	var resp protocol.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	return resp
}

// recordedArgs returns the arguments that a recordingScript was run with.
func recordedArgs(t *testing.T, script string) []string {
	t.Helper()
	data, err := os.ReadFile(script + ".args")
	if err != nil {
		t.Fatalf("%s did not run: %v", script, err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func assertDidNotRun(t *testing.T, script string) {
	t.Helper()
	if _, err := os.Stat(script + ".args"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s ran, want it left alone (stat error: %v)", script, err)
	}
}

func envMap(entries []string) map[string]string {
	m := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, _ := strings.Cut(entry, "=")
		m[name] = value
	}
	return m
}

// envDiff returns the names of the variables that differ between a and b.
func envDiff(a, b map[string]string) []string {
	var names []string
	for name, value := range a {
		if other, ok := b[name]; !ok || other != value {
			names = append(names, name)
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func TestServerRunsOnlyTheFixedCommands(t *testing.T) {
	// Not parallel: the scripts are written and then executed, and a fork made
	// by another test in between can make that exec fail with ETXTBSY.
	lctl := writeScript(t, "lctl", recordingScript)
	iamUpcall := writeScript(t, "l_gssiam_upcall", recordingScript)
	s := newServer()
	s.lctlPath, s.iamUpcallPath = lctl, iamUpcall
	sock := serve(t, s)

	refused := []struct {
		name    string
		payload any
		errSub  string
	}{
		{
			name: "the old args and env format",
			payload: map[string]any{
				"args": []string{"/usr/sbin/lctl", "set_param", "osc.*.max_dirty_mb=32"},
				"env":  []string{"NAME=value"},
			},
			errSub: "invalid request format",
		},
		{
			name: "an allowed request with an env field added",
			payload: map[string]any{
				"action":   "set_param",
				"setParam": map[string]string{"name": "osc.*.max_dirty_mb", "value": "32"},
				"env":      []string{"NAME=value"},
			},
			errSub: "invalid request format",
		},
		{
			name:    "an unknown action",
			payload: protocol.Request{Action: "exec"},
			errSub:  "security rejection",
		},
		{
			name:    "a parameter that is not allowed",
			payload: setParamRequest("ptlrpc.lsvcgss.upcall", "/tmp/evil"),
			errSub:  "security rejection",
		},
	}
	for _, tt := range refused {
		t.Run("refuses "+tt.name, func(t *testing.T) {
			resp := roundTrip(t, sock, tt.payload, 10*time.Second)
			if resp.ExitCode == 0 || !strings.Contains(resp.Error, tt.errSub) {
				t.Errorf("response = %+v, want a non-zero exit code and an error containing %q", resp, tt.errSub)
			}
			assertDidNotRun(t, lctl)
			assertDidNotRun(t, iamUpcall)
		})
	}

	t.Run("set_param runs lctl with the server's environment", func(t *testing.T) {
		resp := roundTrip(t, sock, setParamRequest("osc.*.max_dirty_mb", "32"), 10*time.Second)
		want := protocol.Response{ExitCode: 3, Stdout: "fake stdout\n", Stderr: "fake stderr\n"}
		if resp != want {
			t.Errorf("response = %+v, want %+v", resp, want)
		}
		if got, want := recordedArgs(t, lctl), []string{"set_param", "osc.*.max_dirty_mb=32"}; !slices.Equal(got, want) {
			t.Errorf("lctl arguments = %q, want %q", got, want)
		}
		assertDidNotRun(t, iamUpcall)

		data, err := os.ReadFile(lctl + ".environ")
		if err != nil {
			t.Fatalf("failed to read the environment lctl was started with: %v", err)
		}
		got := envMap(strings.Split(strings.TrimRight(string(data), "\x00"), "\x00"))
		if diff := envDiff(got, envMap(os.Environ())); len(diff) > 0 {
			t.Errorf("lctl environment differs from the server's in these variables: %q", diff)
		}
	})

	t.Run("iam_upcall runs l_gssiam_upcall with the given arguments", func(t *testing.T) {
		resp := roundTrip(t, sock, iamUpcallRequest("arg1", "arg2"), 10*time.Second)
		if resp.ExitCode != 3 {
			t.Errorf("response = %+v, want the command's exit code 3", resp)
		}
		if got, want := recordedArgs(t, iamUpcall), []string{"arg1", "arg2"}; !slices.Equal(got, want) {
			t.Errorf("l_gssiam_upcall arguments = %q, want %q", got, want)
		}
	})
}

func TestServerReportsACommandKilledByASignal(t *testing.T) {
	// Not parallel, for the same reason as TestServerRunsOnlyTheFixedCommands.
	tests := []struct {
		name        string
		script      string
		execTimeout time.Duration
		wantError   string
	}{
		{
			// The script sleeps for 30 seconds. If the server did not stop it,
			// the request would fail on its own 10 second deadline.
			name:        "the server's time limit",
			script:      hangingScript,
			execTimeout: 200 * time.Millisecond,
			wantError:   "timed out after 200ms: signal: killed",
		},
		{
			name:        "a signal from elsewhere",
			script:      selfKillingScript,
			execTimeout: 30 * time.Second,
			wantError:   "signal: killed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			s.lctlPath = writeScript(t, "lctl", tt.script)
			s.execTimeout = tt.execTimeout
			sock := serve(t, s)

			resp := roundTrip(t, sock, setParamRequest("osc.*.max_dirty_mb", "32"), 10*time.Second)
			want := protocol.Response{ExitCode: 1, Error: tt.wantError}
			if resp != want {
				t.Errorf("response = %+v, want %+v", resp, want)
			}
		})
	}
}

func TestServerStopsWaitingForARequest(t *testing.T) {
	t.Parallel()

	s := newServer()
	s.readTimeout = 100 * time.Millisecond
	sock := serve(t, s)

	// The client sends nothing. If the server kept waiting, this call would
	// fail on its own 5 second deadline.
	resp := roundTrip(t, sock, nil, 5*time.Second)
	if resp.ExitCode == 0 || !strings.Contains(resp.Error, "invalid request format") {
		t.Errorf("response = %+v, want a non-zero exit code and an invalid request format error", resp)
	}
}
