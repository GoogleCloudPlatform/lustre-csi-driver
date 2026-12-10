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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/klog/v2"
)

const (
	lnetctlPath    = "/usr/sbin/lnetctl"
	lnetctlTimeout = 30 * time.Second
)

type udspRule struct {
	src      string
	dst      string
	priority int
}

func (r udspRule) addArgs() []string {
	args := []string{"udsp", "add"}
	if r.src != "" {
		args = append(args, "--src", r.src)
	}
	if r.dst != "" {
		args = append(args, "--dst", r.dst)
	}
	args = append(args, "--priority", strconv.Itoa(r.priority))
	return args
}

// rdmaUDSPRules prioritize the o2ib RDMA network for both local source and
// destination peer selection on RDMA-enabled nodes.
var rdmaUDSPRules = []udspRule{
	{src: "o2ib", priority: 0},
	{dst: "o2ib", priority: 0},
}

// HasLnetRDMANetwork reports whether the active LNet networks module parameter
// includes an o2ib network (e.g., "o2ib(rdma0[0,1,2,3]),tcp0(eth0)").
// If the parameter file does not exist, it returns (false, nil).
func HasLnetRDMANetwork() (bool, error) {
	return hasLnetRDMANetwork(lnetNetworkParameterFile)
}

func hasLnetRDMANetwork(networkFile string) (bool, error) {
	data, err := os.ReadFile(networkFile)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read LNet network parameter file %s: %w", networkFile, err)
	}
	for _, entry := range strings.Split(strings.TrimSpace(string(data)), "),") {
		netName, _, ok := strings.Cut(strings.TrimSpace(entry), "(")
		if ok && strings.HasPrefix(netName, "o2ib") {
			return true, nil
		}
	}
	return false, nil
}

type udspShowOutput struct {
	UDSP []udspEntry `json:"udsp"`
}

type udspEntry struct {
	Idx    int        `json:"idx"`
	Src    string     `json:"src"`
	Dst    string     `json:"dst"`
	Rte    string     `json:"rte"`
	Action udspAction `json:"action"`
}

type udspAction struct {
	Priority *int `json:"priority"`
}

// ConfigureRDMAUDSP ensures LNet UDSP rules prioritizing o2ib are configured on the node.
// It queries existing policies with `lnetctl udsp show` and only adds rules that are not
// already present so it is safe to run across pod restarts.
func ConfigureRDMAUDSP(ctx context.Context) error {
	return configureRDMAUDSP(ctx, runLnetctl)
}

func runLnetctl(ctx context.Context, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, lnetctlPath, args...)
	klog.Infof("Executing LNet command: %s", cmd.String())
	return cmd.CombinedOutput()
}

func configureRDMAUDSP(
	ctx context.Context,
	execLnetctl func(ctx context.Context, args []string) ([]byte, error),
) error {
	cmdCtx, cancel := context.WithTimeout(ctx, lnetctlTimeout)
	defer cancel()

	showOut, err := execLnetctl(cmdCtx, []string{"udsp", "show"})
	if err != nil {
		if cmdCtx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("lnetctl udsp show timed out after %s: %w\noutput:\n%s", lnetctlTimeout, err, string(showOut))
		}
		return fmt.Errorf("lnetctl udsp show failed: %w\noutput:\n%s", err, string(showOut))
	}
	if hasLnetctlErrno(showOut) {
		return fmt.Errorf("lnetctl udsp show returned error:\n%s", string(showOut))
	}

	existing, err := parseUDSPShowOutput(showOut)
	if err != nil {
		return err
	}

	for _, rule := range rdmaUDSPRules {
		args := rule.addArgs()
		if hasUDSPRule(existing, rule) {
			klog.Infof("LNet UDSP rule already exists, skipping: %s %s", lnetctlPath, strings.Join(args, " "))
			continue
		}

		out, err := execLnetctl(cmdCtx, args)
		if err != nil {
			if cmdCtx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("lnetctl %s timed out after %s: %w\noutput:\n%s", strings.Join(args, " "), lnetctlTimeout, err, string(out))
			}
			return fmt.Errorf("lnetctl %s failed: %w\noutput:\n%s", strings.Join(args, " "), err, string(out))
		}
		if hasLnetctlErrno(out) {
			return fmt.Errorf("lnetctl %s returned error:\n%s", strings.Join(args, " "), string(out))
		}
		klog.Infof("Configured LNet UDSP rule: %s %s", lnetctlPath, strings.Join(args, " "))
	}

	return nil
}

func parseUDSPShowOutput(output []byte) ([]udspEntry, error) {
	if len(strings.TrimSpace(string(output))) == 0 {
		return nil, nil
	}

	var parsed udspShowOutput
	if err := yaml.Unmarshal(output, &parsed); err != nil {
		return nil, fmt.Errorf("failed to parse lnetctl udsp show output: %w\noutput:\n%s", err, string(output))
	}
	return parsed.UDSP, nil
}

func hasUDSPRule(entries []udspEntry, want udspRule) bool {
	for _, entry := range entries {
		if matchesUDSPRule(entry, want) {
			return true
		}
	}
	return false
}

func matchesUDSPRule(entry udspEntry, want udspRule) bool {
	if entry.Action.Priority == nil || *entry.Action.Priority != want.priority {
		return false
	}
	return normalizeUDSPField(entry.Src) == normalizeUDSPField(want.src) &&
		normalizeUDSPField(entry.Dst) == normalizeUDSPField(want.dst) &&
		normalizeUDSPField(entry.Rte) == ""
}

func normalizeUDSPField(val string) string {
	v := strings.TrimSpace(val)
	if v == "" || strings.EqualFold(v, "NA") {
		return ""
	}
	if v == "o2ib0" {
		return "o2ib"
	}
	return v
}

func hasLnetctlErrno(output []byte) bool {
	if len(strings.TrimSpace(string(output))) == 0 {
		return false
	}
	var doc any
	if err := yaml.Unmarshal(output, &doc); err != nil {
		return false
	}
	return containsNonZeroErrno(doc)
}

func containsNonZeroErrno(v any) bool {
	switch node := v.(type) {
	case map[string]any:
		for k, val := range node {
			if k == "errno" && isNonZeroNumber(val) {
				return true
			}
			if containsNonZeroErrno(val) {
				return true
			}
		}
	case []any:
		for _, elem := range node {
			if containsNonZeroErrno(elem) {
				return true
			}
		}
	}
	return false
}

func isNonZeroNumber(v any) bool {
	switch n := v.(type) {
	case int64:
		return n != 0
	case float64:
		return n != 0
	case int:
		return n != 0
	}
	return false
}
