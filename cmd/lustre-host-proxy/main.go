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
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/upcall/protocol"
)

const (
	defaultSocketPath = "/var/lib/kubelet/plugins/lustre.csi.storage.gke.io/ipc.sock"
	socketEnvVar      = "LUSTRE_IPC_SOCKET"
	timeoutDuration   = 60 * time.Second
	// Connecting to a local socket normally completes at once. A short dial
	// timeout keeps a server that is not accepting from stalling every retry.
	dialTimeout   = 5 * time.Second
	maxRetries    = 5
	retryInterval = 1 * time.Second
)

func main() {
	socketPath := os.Getenv(socketEnvVar)
	if socketPath == "" {
		socketPath = defaultSocketPath
	}
	os.Exit(run(os.Args, socketPath, os.Stdout, os.Stderr))
}

// run sends the request that args describe to the IPC server, copies the
// command's output to stdout and stderr, and returns the exit code to use.
func run(args []string, socketPath string, stdout, stderr io.Writer) int {
	req, err := buildRequest(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	resp, err := sendRequest(socketPath, req, maxRetries, retryInterval, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	if resp.Error != "" {
		_, _ = fmt.Fprintf(stderr, "Container execution error: %s\n", resp.Error)
	}
	_, _ = io.WriteString(stdout, resp.Stdout)
	_, _ = io.WriteString(stderr, resp.Stderr)

	return resp.ExitCode
}

// buildRequest turns the proxy's command line into a request. The kernel runs
// the proxy through the IAM upcall symlink, and the udev rule runs it as
// "lustre-host-proxy set_param <name> <value>".
func buildRequest(args []string) (protocol.Request, error) {
	if len(args) == 0 {
		return protocol.Request{}, fmt.Errorf("missing invocation arguments")
	}

	if filepath.Base(args[0]) == protocol.IamUpcallBinary {
		// args[0] is dropped because the server runs its own l_gssiam_upcall binary.
		return protocol.Request{
			Action:    protocol.ActionIamUpcall,
			IamUpcall: &protocol.IamUpcallRequest{Args: args[1:]},
		}, nil
	}

	if len(args) != 4 || args[1] != string(protocol.ActionSetParam) {
		return protocol.Request{}, fmt.Errorf("usage: %s set_param <name> <value>", args[0])
	}

	return protocol.Request{
		Action:   protocol.ActionSetParam,
		SetParam: &protocol.SetParamRequest{Name: args[2], Value: args[3]},
	}, nil
}

// sendRequest sends req to the IPC server at socketPath and returns its response.
func sendRequest(socketPath string, req protocol.Request, retries int, interval time.Duration, stderr io.Writer) (protocol.Response, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return protocol.Response{}, fmt.Errorf("error marshaling request: %w", err)
	}

	conn, err := dialWithRetry(socketPath, retries, interval, stderr)
	if err != nil {
		return protocol.Response{}, err
	}
	defer func() { _ = conn.Close() }()

	// Set deadlines for read/write operations.
	_ = conn.SetDeadline(time.Now().Add(timeoutDuration))

	if _, err := conn.Write(payload); err != nil {
		return protocol.Response{}, fmt.Errorf("error writing payload to socket: %w", err)
	}

	// Nothing more follows the request, so close the write side.
	if unixConn, ok := conn.(*net.UnixConn); ok {
		_ = unixConn.CloseWrite()
	}

	var resp protocol.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return protocol.Response{}, fmt.Errorf("error decoding response from socket: %w", err)
	}

	return resp, nil
}

// dialWithRetry covers the short gap while the server is starting or restarting.
func dialWithRetry(socketPath string, retries int, interval time.Duration, stderr io.Writer) (net.Conn, error) {
	for attempt := 1; ; attempt++ {
		conn, err := net.DialTimeout("unix", socketPath, dialTimeout)
		if err == nil {
			return conn, nil
		}
		if attempt >= retries {
			return nil, fmt.Errorf("fatal: could not connect to CSI IPC socket %s after %d attempts: %w", socketPath, attempt, err)
		}
		_, _ = fmt.Fprintf(stderr, "Attempt %d: failed to connect to CSI IPC socket %s: %v. Retrying in %v...\n", attempt, socketPath, err, interval)
		time.Sleep(interval)
	}
}
