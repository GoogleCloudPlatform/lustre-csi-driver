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
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/upcall/protocol"
	"k8s.io/klog/v2"
)

const (
	containerSocketPath = "/csi/ipc.sock"
	iamUpcallPath       = "/usr/sbin/l_gssiam_upcall"
	lctlPath            = "/usr/sbin/lctl"
	maxRequestBytes     = 1024 * 1024
	socketWriteTimeout  = 10 * time.Second
)

// server holds the settings that tests replace: the two binaries it may run and its timeouts.
type server struct {
	lctlPath      string
	iamUpcallPath string
	readTimeout   time.Duration
	execTimeout   time.Duration
}

func newServer() *server {
	return &server{
		lctlPath:      lctlPath,
		iamUpcallPath: iamUpcallPath,
		readTimeout:   10 * time.Second,
		execTimeout:   45 * time.Second,
	}
}

// StartServer starts the Unix domain socket server inside the container.
func StartServer(ctx context.Context) error {
	// Clean up old socket if exists.
	if err := os.Remove(containerSocketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove existing socket: %v", err)
	}

	listener, err := net.Listen("unix", containerSocketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on unix socket %s: %w", containerSocketPath, err)
	}

	// Ensure socket permissions allow the root host proxy to connect.
	if err := os.Chmod(containerSocketPath, 0600); err != nil {
		_ = listener.Close()
		return fmt.Errorf("failed to chmod socket: %w", err)
	}

	klog.Infof("Lustre upcall IPC server listening on %s", containerSocketPath)

	go func() {
		<-ctx.Done()
		klog.Info("Shutting down Lustre upcall IPC server")
		_ = listener.Close()
		_ = os.Remove(containerSocketPath)
	}()

	s := newServer()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			klog.Errorf("Failed to accept connection: %v", err)
			continue
		}

		go s.handleConnection(ctx, conn)
	}
}

func (s *server) handleConnection(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	// Without a deadline, a client that connects and sends nothing holds this goroutine forever.
	_ = conn.SetReadDeadline(time.Now().Add(s.readTimeout))

	var req protocol.Request
	// Limit request reading payload size to 1MB to protect against resource exhaustion.
	decoder := json.NewDecoder(io.LimitReader(conn, maxRequestBytes))
	// Unknown fields are an error, which is what refuses the old {args, env} request format.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		klog.Errorf("Refusing upcall request with invalid format: %v", err)
		sendResponse(conn, protocol.Response{ExitCode: 1, Error: fmt.Sprintf("invalid request format: %v", err)})
		return
	}

	sendResponse(conn, s.execute(ctx, req))
}

func sendResponse(conn net.Conn, resp protocol.Response) {
	_ = conn.SetWriteDeadline(time.Now().Add(socketWriteTimeout))
	encoder := json.NewEncoder(conn)
	if err := encoder.Encode(resp); err != nil {
		klog.Errorf("Failed to encode IPC response: %v", err)
	}
}

func (s *server) execute(ctx context.Context, req protocol.Request) protocol.Response {
	binaryPath, cmdArgs, err := s.buildCommand(req)
	if err != nil {
		klog.Errorf("Security rejection: %v", err)
		return protocol.Response{ExitCode: 1, Error: fmt.Sprintf("security rejection: %v", err)}
	}

	klog.V(4).Infof("Executing upcall action %q: %s %q", req.Action, binaryPath, cmdArgs)

	// Enforce a strict execution timeout boundary to protect against resource exhaustion from hung binaries.
	// Uses the parent application context so pending upcalls cancel immediately on driver shutdown.
	ctx, cancel := context.WithTimeout(ctx, s.execTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, binaryPath, cmdArgs...)
	// The command runs with the container's environment. A request has no way to add to it.
	cmd.Env = os.Environ()

	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err = cmd.Run()
	stdout := stdoutBuf.String()
	stderr := stderrBuf.String()

	if err != nil {
		var exitErr *exec.ExitError
		exited := errors.As(err, &exitErr) && exitErr.ExitCode() >= 0
		if !exited && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("timed out after %v: %w", s.execTimeout, err)
		}
		klog.Errorf("Upcall command %s %q failed: %v, stderr: %q", binaryPath, cmdArgs, err, stderr)
		if exited {
			return protocol.Response{
				ExitCode: exitErr.ExitCode(),
				Stdout:   stdout,
				Stderr:   stderr,
			}
		}
		// The command did not start, or a signal such as the timeout's kill
		// ended it, so it has no exit code to pass on. Error carries the
		// reason, because the proxy prints nothing for an exit code alone.
		return protocol.Response{
			ExitCode: 1,
			Error:    err.Error(),
			Stdout:   stdout,
			Stderr:   stderr,
		}
	}

	klog.V(4).Infof("Upcall command %s %q succeeded", binaryPath, cmdArgs)
	return protocol.Response{
		ExitCode: 0,
		Stdout:   stdout,
		Stderr:   stderr,
	}
}

// buildCommand returns the fixed binary and the arguments for a request, or an error if the request is not allowed.
func (s *server) buildCommand(req protocol.Request) (string, []string, error) {
	switch req.Action {
	case protocol.ActionSetParam:
		if req.SetParam == nil {
			return "", nil, errors.New("missing setParam payload")
		}
		if req.IamUpcall != nil {
			return "", nil, errors.New("unexpected iamUpcall payload for set_param action")
		}
		if err := validateSetParam(req.SetParam); err != nil {
			return "", nil, err
		}
		return s.lctlPath, []string{"set_param", req.SetParam.Name + "=" + req.SetParam.Value}, nil

	case protocol.ActionIamUpcall:
		if req.IamUpcall == nil {
			return "", nil, errors.New("missing iamUpcall payload")
		}
		if req.SetParam != nil {
			return "", nil, errors.New("unexpected setParam payload for iam_upcall action")
		}
		if err := validateIamUpcall(req.IamUpcall); err != nil {
			return "", nil, err
		}
		return s.iamUpcallPath, req.IamUpcall.Args, nil

	default:
		return "", nil, fmt.Errorf("unauthorized action: %q", req.Action)
	}
}

// allowedParamName accepts a client subsystem followed by dot-separated
// components. lctl expands glob and brace patterns in a name before it opens
// anything, so the only pattern character allowed is "*", and not in the last
// component.
var allowedParamName = regexp.MustCompile(`^(osc|mdc|llite|ldlm)(\.[A-Za-z0-9_*-]+)*\.[a-z0-9_]+$`)

func validateSetParam(req *protocol.SetParamRequest) error {
	if !isAllowedParam(req.Name) {
		return fmt.Errorf("unauthorized lctl parameter key: %q", req.Name)
	}
	// Values with whitespace are refused. Every parameter the kernel is known
	// to send here takes a single word, and refusing the rest keeps multi-word
	// commands such as a PCC attach from being set by the Lustre server.
	for _, r := range req.Value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("unauthorized whitespace or control character in the value of %q", req.Name)
		}
	}
	return nil
}

func validateIamUpcall(req *protocol.IamUpcallRequest) error {
	for _, arg := range req.Args {
		if strings.ContainsRune(arg, '\x00') {
			return errors.New("invalid NUL byte in iam_upcall argument")
		}
	}
	return nil
}

func isAllowedParam(name string) bool {
	// A parameter named "upcall" holds the path of a program the kernel runs as root.
	if strings.Contains(strings.ToLower(name), "upcall") {
		return false
	}
	return allowedParamName.MatchString(name)
}
