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
	"time"

	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/cloud_provider/lustre"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/cloud_provider/metadata"
	driver "github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/csi_driver"
	kmod "github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/kmod_installer"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/labelcontroller"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/metrics"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/network"
	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/upcall"
	"k8s.io/klog/v2"
	"k8s.io/mount-utils"
)

var (
	endpoint                = flag.String("endpoint", "unix:/tmp/csi.sock", "CSI endpoint")
	nodeID                  = flag.String("nodeid", "", "node id")
	runController           = flag.Bool("controller", false, "run controller service")
	runNode                 = flag.Bool("node", false, "run node service")
	httpEndpoint            = flag.String("http-endpoint", "", "The TCP network address where the prometheus metrics endpoint will listen (example: `:8080`). The default is empty string, which means metrics endpoint is disabled.")
	metricsPath             = flag.String("metrics-path", "/metrics", "The HTTP path where prometheus metrics will be exposed. Default is `/metrics`.")
	lustreAPIEndpoint       = flag.String("lustre-endpoint", "", "Lustre API service endpoint, supported values are autopush, staging and prod.")
	cloudConfigFilePath     = flag.String("cloud-config", "", "Path to GCE cloud provider config")
	enableLegacyLustrePort  = flag.Bool("enable-legacy-lustre-port", false, "If set to true, the CSI driver controller will provision Lustre instance with the gkeSupportEnabled flag")
	enableLabelController   = flag.Bool("enable-label-controller", true, "If true, the label controller will be started.")
	leaderElectionNamespace = flag.String("leader-election-namespace", "", "Namespace where the leader election resource will be created. Required for out-of-cluster deployments.")
	lctlTimeout             = flag.Duration("lctl-timeout", 15*time.Second, "Timeout for lctl commands when configuring Lustre kernel parameters.")

	// These are set at compile time.
	version = "unknown"
)

func main() {
	klog.InitFlags(nil)
	flag.Parse()
	mm := metrics.NewMetricsManager()
	if *httpEndpoint != "" {
		mm.InitializeHTTPHandler(*httpEndpoint, *metricsPath)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := &driver.LustreDriverConfig{
		Name:                   driver.DefaultName,
		Version:                version,
		RunController:          *runController,
		RunNode:                *runNode,
		EnableLegacyLustrePort: *enableLegacyLustrePort,
	}

	if *runNode {
		if *nodeID == "" {
			klog.Fatalf("NodeID cannot be empty for node service")
		}
		config.NodeID = *nodeID

		meta, err := metadata.NewMetadataService(ctx)
		if err != nil {
			klog.Fatalf("Failed to set up metadata service: %v", err)
		}
		klog.Infof("Metadata service setup: %+v", meta)
		config.MetadataService = meta
		config.Mounter = mount.New("")

		netlinker := network.NewNetlink()
		nodeClient := network.NewK8sClient()
		node, err := nodeClient.GetNodeWithRetry(ctx, *nodeID)
		if err != nil {
			klog.Fatalf("Failed to get node %s: %v", *nodeID, err)
		}
		hostOS, err := kmod.GetNodeLabelValue(node, kmod.OSNodeLabel)
		if err != nil {
			klog.Fatalf("Failed to read OS Host Info: %v", err)
		}
		if hostOS == "" {
			klog.Warningf("Node label %q is missing or empty; host proxy and upcall IPC server setup will be skipped", kmod.OSNodeLabel)
		}

		networkIntf := network.Manager(netlinker, nodeClient, meta)
		defaultNic, err := networkIntf.GetPrimaryNIC()
		if err != nil {
			klog.Fatalf("Failed to identify primary NIC: %v", err)
		}

		// Configure RDMA UDSP rules, host proxy, and upcall IPC server only on COS nodes.
		// Other nodes (like Ubuntu) have Lustre client utilities installed natively on the host.
		if hostOS == "cos" {
			rdmaNICs, err := networkIntf.GetRDMANICsIfEnabled(node)
			if err != nil {
				klog.Fatalf("Failed to check RDMA support on node %s: %v", *nodeID, err)
			}
			if len(rdmaNICs) > 0 {
				hasRDMANet, err := kmod.HasLnetRDMANetwork()
				if err != nil {
					klog.Fatalf("Failed to check active LNet RDMA network on node %s: %v", *nodeID, err)
				}
				if !hasRDMANet {
					klog.Warningf("Node %s has RDMA enabled (iRDMA NICs: %v), but active LNet networks do not include o2ib; skipping LNet UDSP configuration. Please upgrade your node pool to apply RDMA LNet settings.", *nodeID, rdmaNICs)
				} else {
					klog.Infof("Node %s has RDMA enabled (iRDMA NICs: %v), configuring LNet UDSP rules...", *nodeID, rdmaNICs)
					if err := kmod.ConfigureRDMAUDSP(ctx); err != nil {
						klog.Fatalf("Failed to configure LNet UDSP rules for RDMA: %v", err)
					}
					klog.Infof("Successfully configured LNet UDSP rules for RDMA.")
				}
			}

			go func() {
				if err := upcall.SetupHostArtifacts(*lctlTimeout); err != nil {
					klog.Errorf("Failed to set up Lustre upcall host artifacts: %v", err)
					return
				}
				if err := upcall.StartServer(ctx); err != nil {
					klog.Errorf("Lustre upcall IPC server failed: %v", err)
				}
			}()
		}

		klog.Info("Retrieving the network interface specified in LNET parameters.")
		// Pass an empty string as expected network because the kmod-installer initContainer is responsible
		// for configuring multi-NIC and loading the module. CSI driver will just read the actual config.
		nics, err := kmod.GetLnetNetwork("", defaultNic)
		if err != nil {
			klog.Fatalf("Failed to get LNET network parameters: %v", err)
		}

		additionalNics := []string{}
		for _, nic := range nics {
			if nic != defaultNic {
				additionalNics = append(additionalNics, nic)
			}
		}

		klog.V(4).Infof("Additional nic(s) %v on Node %v", additionalNics, *nodeID)
		config.AdditionalNics = additionalNics
	}

	if *runController {
		if metrics.IsGKEComponentVersionAvailable() {
			if err := mm.EmitGKEComponentVersion(); err != nil {
				klog.Errorf("Failed to emit GKE component version: %v", err)
			}
		}

		if *lustreAPIEndpoint == "" {
			*lustreAPIEndpoint = "prod"
		}
		cloudProvider, err := lustre.NewCloud(ctx, *cloudConfigFilePath, version, *lustreAPIEndpoint)
		if err != nil {
			klog.Fatalf("Failed to initialize cloud provider: %v", err)
		}
		config.Cloud = cloudProvider
		if *enableLabelController {
			mm.RegisterSuccessfullyLabeledVolumeMetric()
			go func() {
				// Pass empty string for kubeconfig to let controller-runtime handle the flag
				if err := labelcontroller.Start(ctx, cloudProvider, &mm, *leaderElectionNamespace); err != nil {
					klog.Errorf("Label controller failed: %v", err)
				}
			}()
		}
	}

	lustreDriver, err := driver.NewLustreDriver(config)
	if err != nil {
		klog.Fatalf("Failed to initialize Lustre CSI Driver: %v", err)
	}

	klog.Infof("Running Lustre CSI driver version %v", version)
	lustreDriver.Run(*endpoint)
}
