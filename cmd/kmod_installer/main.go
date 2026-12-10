/*
Copyright 2025 Google LLC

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
	"context"
	"flag"
	"runtime"
	"strings"

	gcemetadata "cloud.google.com/go/compute/metadata"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/cloud_provider/metadata"
	kmod "github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/kmod_installer"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/network"
	"k8s.io/klog/v2"
)

var (
	nodeID                 = flag.String("nodeid", "", "Node ID")
	enableLegacyLustrePort = flag.Bool("enable-legacy-lustre-port", false, "If set to true, configure the legacy Lustre LNet port")
	disableMultiNIC        = flag.Bool("disable-multi-nic", false, "If set to true, multi-NIC support is disabled and the driver will only use the default NIC (eth0)")

	// customModuleArgs contains custom module-args arguments for cos-dkms installation provided by user.
	customModuleArgs stringSlice
)

type stringSlice []string

func (s *stringSlice) String() string {
	return strings.Join(*s, ", ")
}

func (s *stringSlice) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func main() {
	klog.InitFlags(nil)
	flag.Var(&customModuleArgs, "custom-module-args", "Custom module-args for cos-dkms install command. (Can be specified multiple times).")
	flag.Parse()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if *nodeID == "" {
		klog.Fatalf("nodeid flag cannot be empty")
	}

	klog.Infof("Starting Lustre kernel module installer for node %s", *nodeID)

	meta, err := metadata.NewMetadataService(ctx)
	if err != nil {
		klog.Fatalf("Failed to set up metadata service: %v", err)
	}

	netlinker := network.NewNetlink()
	nodeClient := network.NewK8sClient()
	networkIntf := network.Manager(netlinker, nodeClient, meta)

	nics, err := networkIntf.GetStandardNICs()
	if err != nil {
		klog.Fatalf("Failed to get standard NIC names: %v", err)
	}
	if len(nics) == 0 {
		klog.Fatal("No standard NICs (gve, idpf, or virtio_net) found")
	}

	primaryNic, err := networkIntf.GetPrimaryNIC()
	if err != nil {
		klog.Fatalf("Failed to identify primary NIC: %v", err)
	}

	effectiveDisableMultiNIC, err := networkIntf.CheckDisableMultiNIC(ctx, *nodeID, nics, *disableMultiNIC)
	if err != nil {
		klog.Fatalf("Failed to check multi-NIC status: %v", err)
	}

	// Check if the kernel modules are already installed.
	isInstalled, err := kmod.IsLustreKmodInstalled(*enableLegacyLustrePort)
	if err != nil {
		klog.Fatalf("Lustre kernel module installation check failed: %v", err)
	}

	node, err := nodeClient.GetNodeWithRetry(ctx, *nodeID)
	if err != nil {
		klog.Fatalf("Failed to get node %s: %v", *nodeID, err)
	}
	hostOS, err := kmod.GetNodeLabelValue(node, kmod.OSNodeLabel)
	if err != nil {
		klog.Fatalf("Failed to read OS Host Info: %v", err)
	}
	previewClientVersion, err := kmod.GetNodeLabelValue(node, kmod.PreviewClientLabel)
	if err != nil {
		klog.Fatalf("Failed to read preview client version: %v", err)
	}

	var rdmaNICs []string
	if hostOS == "cos" {
		var err error
		rdmaNICs, err = networkIntf.GetRDMANICsIfEnabled(node)
		if err != nil {
			klog.Fatalf("Failed to check RDMA support on node %s: %v", *nodeID, err)
		}
		if len(rdmaNICs) > 0 {
			klog.Infof("Node %s is an RDMA supported node (iRDMA NICs: %v), configuring symmetric routing...", *nodeID, rdmaNICs)
			if err := networkIntf.ConfigureRDMASymmetricRouting(nics, rdmaNICs); err != nil {
				klog.Fatalf("Failed to configure RDMA symmetric routing: %v", err)
			}
			klog.Infof("Successfully configured RDMA symmetric routing.")
		}
	}

	if isInstalled {
		// Check if the current configuration matches the expectation.
		var expectedNetwork string
		if len(rdmaNICs) > 0 {
			cpuPartitions := kmod.CalculateCPUPartitions(runtime.NumCPU(), len(rdmaNICs))
			expectedNetwork = kmod.BuildRDMALnetNetworkString(rdmaNICs, primaryNic, cpuPartitions)
		} else {
			expectedNetwork = kmod.BuildLnetNetworkString(nics, primaryNic, effectiveDisableMultiNIC)
		}
		if _, err = kmod.GetLnetNetwork(expectedNetwork, primaryNic); err != nil {
			klog.Fatalf("Failed to get LNET network parameters: %v", err)
		}

		klog.Info("Lustre kernel module is already installed. Exiting successfully.")
		return
	}

	klog.Info("Lustre kernel module is not installed. Proceeding with installation.")

	switch hostOS {
	case "cos":
		err = kmod.InstallLustreKmodOnCos(ctx, *enableLegacyLustrePort, customModuleArgs, nics, rdmaNICs, effectiveDisableMultiNIC, primaryNic, previewClientVersion)
		if err != nil {
			klog.Fatalf("Failed to install lustre kernel modules on COS: %v", err)
		}
	case "ubuntu":
		scopes, err := gcemetadata.ScopesWithContext(ctx, "")
		if err != nil {
			klog.Warningf("Failed to get service account scopes from GCE metadata: %v", err)
		} else {
			hasCloudPlatformScope := false
			for _, scope := range scopes {
				if scope == "https://www.googleapis.com/auth/cloud-platform" {
					hasCloudPlatformScope = true
					break
				}
			}
			if !hasCloudPlatformScope {
				klog.Fatalf("The https://www.googleapis.com/auth/cloud-platform scope is missing. This is required for installing Lustre packages from Artifact Registry")
			}
		}
		err = kmod.InstallLustreKmodOnUbuntu(ctx, *enableLegacyLustrePort, customModuleArgs, nics, effectiveDisableMultiNIC, primaryNic, previewClientVersion)
		if err != nil {
			klog.Fatalf("Failed to install lustre kernel modules on Ubuntu: %v", err)
		}
	case "windows":
		klog.Warning("Lustre kernel modules are not supported on Windows nodes.")
	default:
		klog.Fatalf("Unsupported or unknown Host OS: %q. Cannot perform Lustre kernel module installation", hostOS)
	}

	klog.Info("Successfully installed Lustre kernel modules.")
}
