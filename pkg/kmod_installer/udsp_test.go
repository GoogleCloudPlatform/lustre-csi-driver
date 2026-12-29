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

package kmodinstaller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
)

type fakeExitError struct {
	code int
}

func (e fakeExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

func (e fakeExitError) ExitCode() int {
	return e.code
}

func TestConfigureRDMAUDSP(t *testing.T) {
	t.Parallel()

	addSrcArgs := []string{"udsp", "add", "--src", "o2ib", "--priority", "0"}
	addDstArgs := []string{"udsp", "add", "--dst", "o2ib", "--priority", "0"}
	alreadyExistsErr := fakeExitError{code: int(syscall.EALREADY)}

	tests := []struct {
		name        string
		addErrByArg map[string]error
		wantCalls   [][]string
		wantErr     bool
		wantErrSub  string
	}{
		{
			name: "Adds both src and dst rules successfully",
			wantCalls: [][]string{
				addSrcArgs,
				addDstArgs,
			},
		},
		{
			name: "Both rules already exist (EALREADY) succeeds",
			addErrByArg: map[string]error{
				strings.Join(addSrcArgs, " "): alreadyExistsErr,
				strings.Join(addDstArgs, " "): alreadyExistsErr,
			},
			wantCalls: [][]string{
				addSrcArgs,
				addDstArgs,
			},
		},
		{
			name: "Src rule already exists (EALREADY) still adds dst rule",
			addErrByArg: map[string]error{
				strings.Join(addSrcArgs, " "): alreadyExistsErr,
			},
			wantCalls: [][]string{
				addSrcArgs,
				addDstArgs,
			},
		},
		{
			name: "First udsp add failure stops and returns error",
			addErrByArg: map[string]error{
				strings.Join(addSrcArgs, " "): fakeExitError{code: 1},
			},
			wantCalls: [][]string{
				addSrcArgs,
			},
			wantErr:    true,
			wantErrSub: "lnetctl udsp add --src o2ib --priority 0 failed",
		},
		{
			name: "Second udsp add failure returns error",
			addErrByArg: map[string]error{
				strings.Join(addDstArgs, " "): errors.New("exit status 1"),
			},
			wantCalls: [][]string{
				addSrcArgs,
				addDstArgs,
			},
			wantErr:    true,
			wantErrSub: "lnetctl udsp add --dst o2ib --priority 0 failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls [][]string
			err := configureRDMAUDSP(context.Background(), func(_ context.Context, args []string) ([]byte, error) {
				calls = append(calls, slices.Clone(args))
				key := strings.Join(args, " ")
				if addErr := tc.addErrByArg[key]; addErr != nil {
					return []byte("add failed"), addErr
				}
				return nil, nil
			})

			if (err != nil) != tc.wantErr {
				t.Fatalf("configureRDMAUDSP() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErrSub != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrSub)) {
				t.Errorf("configureRDMAUDSP() error = %v, want substring %q", err, tc.wantErrSub)
			}
			if diff := cmp.Diff(tc.wantCalls, calls); diff != "" {
				t.Errorf("lnetctl call sequence mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestConfigureRDMAUDSP_ContextDeadlineExceeded(t *testing.T) {
	t.Parallel()

	expiredCtx, expiredCancel := context.WithTimeout(context.Background(), 0)
	defer expiredCancel()
	<-expiredCtx.Done()

	err := configureRDMAUDSP(expiredCtx, func(cmdCtx context.Context, _ []string) ([]byte, error) {
		return []byte("timed out"), cmdCtx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("configureRDMAUDSP() error = %v, want timeout error", err)
	}
}

func TestHasLnetRDMANetwork(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		fileContent string
		fileMissing bool
		isDir       bool
		want        bool
		wantErr     bool
	}{
		{
			name:        "File missing returns false without error",
			fileMissing: true,
			want:        false,
		},
		{
			name:        "Empty file returns false",
			fileContent: "",
			want:        false,
		},
		{
			name:        "TCP only single NIC returns false",
			fileContent: "tcp0(eth0)\n",
			want:        false,
		},
		{
			name:        "TCP only multi NIC returns false",
			fileContent: "tcp0(eth0,eth1)\n",
			want:        false,
		},
		{
			name:        "RDMA o2ib and tcp0 returns true",
			fileContent: "o2ib(rdma0[0,1,2,3],rdma1[4,5,6,7]),tcp0(eth0)\n",
			want:        true,
		},
		{
			name:        "RDMA o2ib0 and tcp0 returns true",
			fileContent: "o2ib0(rdma0),tcp0(eth0)\n",
			want:        true,
		},
		{
			name:        "tcp0 followed by o2ib returns true",
			fileContent: "tcp0(eth0),o2ib(rdma0)\n",
			want:        true,
		},
		{
			name:    "Unreadable file returns error",
			isDir:   true,
			want:    false,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			networkFile := filepath.Join(t.TempDir(), "networks")
			if !tc.fileMissing {
				if tc.isDir {
					if err := os.Mkdir(networkFile, 0o755); err != nil {
						t.Fatalf("Failed to create temp dir: %v", err)
					}
				} else {
					if err := os.WriteFile(networkFile, []byte(tc.fileContent), 0o644); err != nil {
						t.Fatalf("Failed to write temp file: %v", err)
					}
				}
			}

			got, err := hasLnetRDMANetwork(networkFile)
			if (err != nil) != tc.wantErr {
				t.Fatalf("hasLnetRDMANetwork() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("hasLnetRDMANetwork() = %v, want %v", got, tc.want)
			}
		})
	}
}
