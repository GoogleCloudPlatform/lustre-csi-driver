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

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/upcall/protocol"
)

func TestBuildRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		want    protocol.Request
		wantErr bool
	}{
		{
			name: "IAM upcall symlink drops argv[0]",
			args: []string{"/etc/udev/l_gssiam_upcall", "1234", "/mnt/lustre"},
			want: protocol.Request{
				Action:    protocol.ActionIamUpcall,
				IamUpcall: &protocol.IamUpcallRequest{Args: []string{"1234", "/mnt/lustre"}},
			},
		},
		{
			name: "IAM upcall symlink with no arguments",
			args: []string{"/etc/udev/l_gssiam_upcall"},
			want: protocol.Request{
				Action:    protocol.ActionIamUpcall,
				IamUpcall: &protocol.IamUpcallRequest{Args: []string{}},
			},
		},
		{
			name: "set_param with a simple value",
			args: []string{"/etc/udev/lustre-host-proxy", "set_param", "osc.*.max_dirty_mb", "32"},
			want: protocol.Request{
				Action:   protocol.ActionSetParam,
				SetParam: &protocol.SetParamRequest{Name: "osc.*.max_dirty_mb", Value: "32"},
			},
		},
		{
			name: "set_param with an equals sign in the value",
			args: []string{"/etc/udev/lustre-host-proxy", "set_param", "osc.lustre-OST0000-osc-ffff8801.import", "connection=10.0.0.1@tcp::1"},
			want: protocol.Request{
				Action: protocol.ActionSetParam,
				SetParam: &protocol.SetParamRequest{
					Name:  "osc.lustre-OST0000-osc-ffff8801.import",
					Value: "connection=10.0.0.1@tcp::1",
				},
			},
		},
		{
			name: "set_param with an empty value",
			args: []string{"/etc/udev/lustre-host-proxy", "set_param", "osc.*.max_dirty_mb", ""},
			want: protocol.Request{
				Action:   protocol.ActionSetParam,
				SetParam: &protocol.SetParamRequest{Name: "osc.*.max_dirty_mb", Value: ""},
			},
		},
		{
			name:    "no arguments at all",
			args:    nil,
			wantErr: true,
		},
		{
			name:    "the old form that names a binary",
			args:    []string{"/etc/udev/lustre-host-proxy", "/usr/sbin/lctl", "set_param", "osc.*.max_dirty_mb=32"},
			wantErr: true,
		},
		{
			name:    "set_param without a value",
			args:    []string{"/etc/udev/lustre-host-proxy", "set_param", "osc.*.max_dirty_mb"},
			wantErr: true,
		},
		{
			name:    "set_param with an extra argument",
			args:    []string{"/etc/udev/lustre-host-proxy", "set_param", "osc.*.max_dirty_mb", "32", "extra"},
			wantErr: true,
		},
		{
			name:    "a subcommand other than set_param",
			args:    []string{"/etc/udev/lustre-host-proxy", "get_param", "osc.*.max_dirty_mb", "32"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := buildRequest(tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("buildRequest() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(tt.want)
				t.Errorf("buildRequest() = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

// shortTempDir returns a directory whose path is short enough to hold a Unix socket.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "proxy-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// answerOnce accepts one connection, answers it with resp, and delivers the raw JSON request it read.
func answerOnce(listener net.Listener, resp protocol.Response) <-chan string {
	rawRequest := make(chan string, 1)
	go func() {
		defer close(rawRequest)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

		var request json.RawMessage
		if err := json.NewDecoder(conn).Decode(&request); err != nil {
			return
		}
		rawRequest <- string(request)
		_ = json.NewEncoder(conn).Encode(resp)
	}()
	return rawRequest
}

func TestRunSendsOnlyTheTypedRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		args        []string
		wantRequest string
	}{
		{
			name:        "set_param from the udev rule",
			args:        []string{"/etc/udev/lustre-host-proxy", "set_param", "osc.*.max_dirty_mb", "32"},
			wantRequest: `{"action":"set_param","setParam":{"name":"osc.*.max_dirty_mb","value":"32"}}`,
		},
		{
			name:        "IAM upcall through the symlink",
			args:        []string{"/etc/udev/l_gssiam_upcall", "1234", "/mnt/lustre"},
			wantRequest: `{"action":"iam_upcall","iamUpcall":{"args":["1234","/mnt/lustre"]}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sock := filepath.Join(shortTempDir(t), "ipc.sock")
			listener, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatalf("failed to listen on test socket: %v", err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			rawRequest := answerOnce(listener, protocol.Response{ExitCode: 3, Stdout: "out\n", Stderr: "err\n", Error: "boom"})

			var stdout, stderr bytes.Buffer
			if got := run(tt.args, sock, &stdout, &stderr); got != 3 {
				t.Errorf("run() = %d, want the command's exit code 3", got)
			}
			if got := stdout.String(); got != "out\n" {
				t.Errorf("stdout = %q, want %q", got, "out\n")
			}
			if got, want := stderr.String(), "Container execution error: boom\nerr\n"; got != want {
				t.Errorf("stderr = %q, want %q", got, want)
			}

			// The whole request is compared, so anything extra on the wire, such as
			// the host environment, fails the test.
			select {
			case got := <-rawRequest:
				if got != tt.wantRequest {
					t.Errorf("request on the wire = %s, want %s", got, tt.wantRequest)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("the server received no request")
			}
		})
	}
}

func TestRunRefusesOtherCommandLines(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	sock := filepath.Join(shortTempDir(t), "ipc.sock")
	got := run([]string{"/etc/udev/lustre-host-proxy", "/usr/sbin/lctl", "set_param", "osc.*.max_dirty_mb=32"}, sock, &stdout, &stderr)
	if got != 1 || !strings.Contains(stderr.String(), "usage:") {
		t.Errorf("run() = %d with stderr %q, want exit code 1 and a usage message", got, stderr.String())
	}
}

func TestSendRequestRetriesUntilTheServerListens(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(shortTempDir(t), "ipc.sock")
	started := make(chan net.Listener, 1)
	go func() {
		defer close(started)
		time.Sleep(100 * time.Millisecond)
		listener, err := net.Listen("unix", sock)
		if err != nil {
			return
		}
		answerOnce(listener, protocol.Response{Stdout: "ok"})
		started <- listener
	}()
	t.Cleanup(func() {
		if listener := <-started; listener != nil {
			_ = listener.Close()
		}
	})

	resp, err := sendRequest(sock, protocol.Request{Action: protocol.ActionIamUpcall, IamUpcall: &protocol.IamUpcallRequest{}}, 100, 20*time.Millisecond, io.Discard)
	if err != nil {
		t.Fatalf("sendRequest() error = %v, want it to keep trying until the server listens", err)
	}
	if resp.Stdout != "ok" {
		t.Errorf("sendRequest() = %+v, want the server's answer", resp)
	}
}

func TestSendRequestGivesUp(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(shortTempDir(t), "ipc.sock")
	req := protocol.Request{Action: protocol.ActionIamUpcall, IamUpcall: &protocol.IamUpcallRequest{}}

	tests := []struct {
		retries int
		errSub  string
	}{
		{retries: 3, errSub: "after 3 attempts"},
		{retries: 0, errSub: "after 1 attempts"},
	}
	for _, tt := range tests {
		_, err := sendRequest(sock, req, tt.retries, time.Millisecond, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.errSub) {
			t.Errorf("sendRequest() with %d retries: error = %v, want one containing %q", tt.retries, err, tt.errSub)
		}
	}
}
