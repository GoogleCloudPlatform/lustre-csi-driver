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
