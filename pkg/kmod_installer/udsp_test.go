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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestConfigureRDMAUDSP(t *testing.T) {
	t.Parallel()

	showArgs := []string{"udsp", "show"}
	addSrcArgs := []string{"udsp", "add", "--src", "o2ib", "--priority", "0"}
	addDstArgs := []string{"udsp", "add", "--dst", "o2ib", "--priority", "0"}

	tests := []struct {
		name        string
		showOut     string
		showErr     error
		addOutByArg map[string]string
		addErrByArg map[string]error
		wantCalls   [][]string
		wantErr     bool
		wantErrSub  string
	}{
		{
			name:    "Empty udsp show output adds both src and dst rules",
			showOut: "",
			wantCalls: [][]string{
				showArgs,
				addSrcArgs,
				addDstArgs,
			},
		},
		{
			name:    "Empty udsp YAML block adds both src and dst rules",
			showOut: "udsp:\n",
			wantCalls: [][]string{
				showArgs,
				addSrcArgs,
				addDstArgs,
			},
		},
		{
			name: "Both rules already exist with o2ib skips both adds",
			showOut: `udsp:
    - idx: 0
      src: o2ib
      dst: NA
      rte: NA
      action:
          priority: 0
    - idx: 1
      src: NA
      dst: o2ib
      rte: NA
      action:
          priority: 0
`,
			wantCalls: [][]string{
				showArgs,
			},
		},
		{
			name: "Both rules already exist with o2ib0 skips both adds",
			showOut: `udsp:
    - idx: 0
      src: o2ib0
      dst: NA
      rte: NA
      action:
          priority: 0
    - idx: 1
      src: NA
      dst: o2ib0
      rte: NA
      action:
          priority: 0
`,
			wantCalls: [][]string{
				showArgs,
			},
		},
		{
			name: "Only src rule exists adds missing dst rule",
			showOut: `udsp:
    - idx: 0
      src: o2ib0
      dst: NA
      rte: NA
      action:
          priority: 0
`,
			wantCalls: [][]string{
				showArgs,
				addDstArgs,
			},
		},
		{
			name: "Only dst rule exists adds missing src rule",
			showOut: `udsp:
    - idx: 0
      src: NA
      dst: o2ib0
      rte: NA
      action:
          priority: 0
`,
			wantCalls: [][]string{
				showArgs,
				addSrcArgs,
			},
		},
		{
			name: "Non-matching rules do not suppress adding o2ib priority 0 rules",
			showOut: `udsp:
    - idx: 0
      src: o2ib0
      dst: NA
      rte: NA
      action:
          priority: 1
    - idx: 1
      src: o2ib0
      dst: o2ib0
      rte: NA
      action:
          priority: 0
    - idx: 2
      src: o2ib0
      dst: NA
      rte: 10.0.0.1@tcp
      action:
          priority: 0
    - idx: 3
      src: o2ib1
      dst: NA
      rte: NA
      action:
          priority: 0
    - idx: 4
      src: 10.0.1.5@o2ib
      dst: NA
      rte: NA
    - idx: 5
      src: NA
      dst: o2ib0
      rte: NA
`,
			wantCalls: [][]string{
				showArgs,
				addSrcArgs,
				addDstArgs,
			},
		},
		{
			name:       "udsp show failure returns error without running adds",
			showOut:    "show:\n    - udsp:\n          errno: -19\n          descr: \"cannot get udsp: No such device\"\n",
			showErr:    errors.New("exit status 1"),
			wantCalls:  [][]string{showArgs},
			wantErr:    true,
			wantErrSub: "lnetctl udsp show failed",
		},
		{
			name:       "udsp show YAML errno with exit code 0 returns error without running adds",
			showOut:    "show:\n    - udsp:\n          errno: -19\n          descr: \"cannot get udsp: No such device\"\n",
			wantCalls:  [][]string{showArgs},
			wantErr:    true,
			wantErrSub: "lnetctl udsp show returned error",
		},
		{
			name:    "udsp add YAML errno with exit code 0 returns error",
			showOut: "",
			addOutByArg: map[string]string{
				strings.Join(addSrcArgs, " "): "add:\n    - udsp:\n          errno: -22\n          descr: \"cannot add udsp: Invalid argument\"\n",
			},
			wantCalls: [][]string{
				showArgs,
				addSrcArgs,
			},
			wantErr:    true,
			wantErrSub: "lnetctl udsp add --src o2ib --priority 0 returned error",
		},
		{
			name:       "malformed YAML from udsp show returns parse error",
			showOut:    "udsp: [not: valid: yaml",
			wantCalls:  [][]string{showArgs},
			wantErr:    true,
			wantErrSub: "failed to parse lnetctl udsp show output",
		},
		{
			name:    "first udsp add failure stops and returns error",
			showOut: "",
			addErrByArg: map[string]error{
				strings.Join(addSrcArgs, " "): errors.New("exit status 1"),
			},
			wantCalls: [][]string{
				showArgs,
				addSrcArgs,
			},
			wantErr:    true,
			wantErrSub: "lnetctl udsp add --src o2ib --priority 0 failed",
		},
		{
			name:    "second udsp add failure returns error",
			showOut: "",
			addErrByArg: map[string]error{
				strings.Join(addDstArgs, " "): errors.New("exit status 1"),
			},
			wantCalls: [][]string{
				showArgs,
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
				if key == "udsp show" {
					return []byte(tc.showOut), tc.showErr
				}
				if addErr := tc.addErrByArg[key]; addErr != nil {
					return []byte("add failed"), addErr
				}
				if addOut := tc.addOutByArg[key]; addOut != "" {
					return []byte(addOut), nil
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
