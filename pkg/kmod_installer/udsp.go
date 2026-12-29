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
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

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

// ConfigureRDMAUDSP ensures LNet UDSP rules prioritizing o2ib are configured on the node.
// Calling `lnetctl udsp add` is idempotent in the kernel: it adds the rule or updates its
// priority with exit 0, and returns EALREADY (exit 114) if the exact rule already exists.
func ConfigureRDMAUDSP(ctx context.Context) error {
	return configureRDMAUDSP(ctx, runLnetctl)
}

func runLnetctl(ctx context.Context, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, lnetctlPath, args...)
	klog.Infof("Executing LNet command: %s", cmd.String())
	return cmd.CombinedOutput()
}

func isAlreadyExistsExitError(err error) bool {
	var exitErr interface{ ExitCode() int }
	return errors.As(err, &exitErr) && exitErr.ExitCode() == int(syscall.EALREADY)
}

func configureRDMAUDSP(
	ctx context.Context,
	execLnetctl func(ctx context.Context, args []string) ([]byte, error),
) error {
	cmdCtx, cancel := context.WithTimeout(ctx, lnetctlTimeout)
	defer cancel()

	for _, rule := range rdmaUDSPRules {
		args := rule.addArgs()
		out, err := execLnetctl(cmdCtx, args)
		if err != nil {
			if isAlreadyExistsExitError(err) {
				klog.Infof("LNet UDSP rule already exists: %s %s", lnetctlPath, strings.Join(args, " "))
				continue
			}
			if cmdCtx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("lnetctl %s timed out after %s: %w\noutput:\n%s", strings.Join(args, " "), lnetctlTimeout, err, string(out))
			}
			return fmt.Errorf("lnetctl %s failed: %w\noutput:\n%s", strings.Join(args, " "), err, string(out))
		}
		klog.Infof("Configured LNet UDSP rule: %s %s", lnetctlPath, strings.Join(args, " "))
	}

	return nil
}
