// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/releaseinfo"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/controller"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/onie"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(networkingv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	if releaseinfo.PrintRequested() || version.PrintRequested("sonic-operator-manager") {
		return
	}
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var observeOnly bool
	var allowAuthoritativeVLANs bool
	var allowBreakout bool
	var allowNetworkConfig bool
	var enableSwitchConfigCompiler bool
	var deliverSwitchConfig bool
	var switchConfigOwnership bool
	var switchConfigRecoveryOnSwitch bool
	var enableSwitchletDelivery bool
	var switchConfigStagedRollout bool
	var enableIntentCompiler bool
	var intentVLANRange, intentVNIRange string
	var intentRouteTargetASN uint
	var intentReleaseGroup string
	var allowHostConfig bool
	var allowFRRMigration bool
	var allowTrafficPolicy bool
	var allowRedundancy bool
	var allowArtifacts bool
	var artifactConcurrency int
	var disableProvisionsingServer bool
	var httpServerAddr, onieImagesDir, onieConfigFile, ztpConfigFile, ztpMode, bootstrapControlKubeconfigFile string
	var httpServerTLSCertFile, httpServerTLSKeyFile string
	var enrollmentOpts enrollmentFlags
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.BoolVar(&observeOnly, "observe-only", true,
		"Observe switches without device writes or ZTP/ONIE provisioning. VLAN writes also require managementPolicy=Manage. Authoritative VLANs require a separate opt-in. Admin-state changes also require the individual interface annotation sonic.k8c.io/manage-admin-state=true.")
	flag.BoolVar(&allowAuthoritativeVLANs, "allow-authoritative-vlans", false,
		"Allow automatic entire-VLAN reconciliation and guarded deletion. Requires observe-only=false, managementPolicy=Manage, explicit adoption of existing VLANs, and agent write gates.")
	flag.BoolVar(&allowBreakout, "allow-breakout", false,
		"Allow guarded port breakout. Requires observe-only=false, managementPolicy=Manage and agent breakout/write gates. Deletion never reverses hardware layout.")
	flag.BoolVar(&allowNetworkConfig, "allow-network-config", false,
		"Allow additive network configuration. Requires observe-only=false, individual managementPolicy=Manage and agent network/write gates. Resource deletion leaves device configuration intact.")
	flag.BoolVar(&enableSwitchConfigCompiler, "enable-switchconfig-compiler", false,
		"Compile the device resources of each Switch into its SwitchConfig and Secret in the sonic-switches namespace, which must exist (config/switchconfig creates it). Adds Compiled and Applied conditions to source objects and a Compiled condition to each Switch. The compiler writes no device configuration.")
	flag.BoolVar(&deliverSwitchConfig, "deliver-switchconfig", false,
		"Deliver each SwitchConfig generation to the switch agent over the existing mTLS channel and report appliedGeneration, attemptedGeneration, conditions and per-object Applied conditions. Requires enable-switchconfig-compiler=true. Delivered network kinds are then no longer written by their per-kind reconcilers; every per-kind check, manager and agent write gate still applies. Port, MLAG, EVPN, EVPNPeer, FRRMigration, VLAN, breakout, management and system keep their per-kind write path.")
	flag.BoolVar(&switchConfigRecoveryOnSwitch, "switchconfig-recovery-on-switch", false,
		"Leave recovery of the kinds delivered through SwitchConfig to the switch's transaction engine: the manager no longer adds the network recovery finalizer or the recorded request to those objects and calls no recovery RPC for them. Objects that still carry the finalizer are recovered once, then the finalizer is removed. Every delivery then requires the agent's transaction engine; an agent without --switchconfig-transactions refuses it and writes nothing. Kinds on their per-kind write path keep controller-driven recovery. Requires deliver-switchconfig=true.")
	flag.BoolVar(&switchConfigOwnership, "switchconfig-ownership", false,
		"Send each SwitchConfig generation with its ownership: the claims of every existing object of a delivered kind, spec.ownership and an operator's confirmation (annotation sonic.k8c.io/confirm-ownership=<generation>). An agent with --switchconfig-ownership-file then deletes the configuration of objects a generation drops, and refuses observed keys. Kinds whose write gates are closed are never deleted. Requires deliver-switchconfig=true.")
	flag.BoolVar(&enableSwitchletDelivery, "enable-switchlet-delivery", false,
		"Honour spec.configDelivery: Switchlet on Switches: the manager then never dials such a switch, skips its SwitchConfig delivery and its per-kind writes, mirrors the generations the switch's switchlet writes into the SwitchConfig status, and reports SwitchletConnected from the switch's Lease. Off, every Switch is delivered by push whatever the field says, and a Switch that asks for Switchlet reports SwitchletConnected False with reason SwitchletDeliveryDisabled.")
	flag.BoolVar(&switchConfigStagedRollout, "switchconfig-staged-rollout", false,
		"Release new SwitchConfig revisions of the switches of a Fabric with spec.rollout in batches (switches join a Fabric with the label sonic.k8c.io/fabric). The compiler holds a changed revision, and sends nothing to the switch, until the switch's batch is released; Switch status.pendingSwitchConfig shows the held revision. A batch completes when its switches report appliedGeneration == generation with Configured, Running and Persisted True, so it needs deliver-switchconfig or a switch that reports SwitchConfig status. Kinds still written by their per-kind reconcilers are not staged. Requires enable-switchconfig-compiler=true.")
	flag.BoolVar(&enableIntentCompiler, "enable-intent-compiler", false,
		"Compile the intent kinds VPC, Subnet, VPCPeering and External into device objects (SwitchVRF, SwitchVLAN, SwitchVLANVNI, SwitchL3Interface, SwitchBGP, SwitchBGPPeer) in Manage policy, owned by the intent object. The intent compiler never changes a device object it did not create. The produced objects pass through the same write gates as any other device object. Requires enable-switchconfig-compiler=true.")
	flag.StringVar(&intentVLANRange, "intent-vlan-range", "1000-2999", "VLAN IDs the intent compiler allocates to Subnets, as min-max.")
	flag.StringVar(&intentVNIRange, "intent-vni-range", "100000-199999", "VNIs the intent compiler allocates to Subnets, as min-max.")
	flag.UintVar(&intentRouteTargetASN, "intent-route-target-asn", 65000, "Two-octet ASN of the route targets (<asn>:<vni>) the intent compiler allocates to Subnets.")
	flag.StringVar(&intentReleaseGroup, "intent-release-group", controller.DefaultIntentReleaseGroup,
		"Group whose members the admission policy config/intent-products lets delete a released SwitchVLAN or a placeholder of the intent layer (which frees its VLAN ID and ports for other tenants). Must equal the policy's variable releaseGroup; the manager checks it and names the group in its messages.")
	flag.BoolVar(&allowHostConfig, "allow-host-config", false, "Allow typed management and system configuration with switch-local management rollback; requires observe-only=false and per-resource Manage policy.")
	flag.IntVar(&artifactConcurrency, "artifact-concurrency", 4, "Number of SwitchArtifacts (switches) reconciled in parallel.")
	flag.BoolVar(&allowArtifacts, "allow-artifacts", false, "Allow immutable declared artifact lifecycle with an independently installed switch-local recovery supervisor.")
	flag.BoolVar(&allowFRRMigration, "allow-frr-migration", false,
		"Allow approved empty-routing FRR migration. Requires allow-network-config=true, observe-only=false, managementPolicy=Manage, a matching approvedDigest and agent migration/write gates.")
	flag.BoolVar(&allowTrafficPolicy, "allow-traffic-policy", false,
		"Allow guarded ACL and QoS configuration and recovery. Requires allow-network-config=true, observe-only=false, managementPolicy=Manage and agent traffic/network/write gates.")
	flag.BoolVar(&allowRedundancy, "allow-redundancy", false,
		"Allow guarded MLAG and EVPN/VXLAN configuration and recovery. Requires allow-network-config=true, observe-only=false, managementPolicy=Manage and agent redundancy/network/write gates. MLAG requires reciprocal Manage peer preflight.")
	flag.StringVar(&httpServerAddr, "http-server-address", "0", "The address the HTTP server for ZTP and ONIE binds to, e.g. :8082. Leave as 0 to disable it.")
	flag.StringVar(&ztpConfigFile, "ztp-config-file", "/etc/ztp.json", "Config file containing the parameters to render ZTP scripts.")
	flag.StringVar(&ztpMode, "ztp-mode", "templates", "ZTP source: templates, configmap, or generated. Configmap mode serves the referenced script verbatim; generated mode renders from Switch objects.")
	flag.StringVar(&bootstrapControlKubeconfigFile, "bootstrap-control-kubeconfig-file", "", "Optional kubeconfig file injected into generated containers that set injectControlKubeconfig=true.")
	flag.StringVar(&onieImagesDir, "onie-images-dir", "/var/lib/sonic-operator/onie", "The directory which contains the ONIE and SONiC installer image files.")
	flag.StringVar(&onieConfigFile, "onie-config-file", "/etc/onie.json", "Config file containing machine-to-image mappings for ONIE provisioning.")
	flag.BoolVar(&disableProvisionsingServer, "disable-static-config", false, "If set, the HTTP server for ZTP and ONIE will not be started.")
	flag.StringVar(&httpServerTLSCertFile, "http-server-tls-cert-file", "", "Serve ZTP, ONIE and enrollment over HTTPS with this certificate, for switches whose ONIE supports HTTPS. Requires --http-server-tls-key-file.")
	flag.StringVar(&httpServerTLSKeyFile, "http-server-tls-key-file", "", "Private key for --http-server-tls-cert-file.")
	enrollmentOpts.bind(flag.CommandLine)
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if (httpServerTLSCertFile == "") != (httpServerTLSKeyFile == "") {
		setupLog.Error(nil, "--http-server-tls-cert-file and --http-server-tls-key-file must be set together")
		os.Exit(1)
	}
	if deliverSwitchConfig && !enableSwitchConfigCompiler {
		setupLog.Error(nil, "--deliver-switchconfig requires --enable-switchconfig-compiler")
		os.Exit(1)
	}
	if switchConfigOwnership && !deliverSwitchConfig {
		setupLog.Error(nil, "--switchconfig-ownership requires --deliver-switchconfig")
		os.Exit(1)
	}
	if switchConfigRecoveryOnSwitch && !deliverSwitchConfig {
		setupLog.Error(nil, "--switchconfig-recovery-on-switch requires --deliver-switchconfig")
		os.Exit(1)
	}
	switchutil.EnableSwitchletDelivery(enableSwitchletDelivery)
	if enableIntentCompiler && !enableSwitchConfigCompiler {
		setupLog.Error(nil, "--enable-intent-compiler requires --enable-switchconfig-compiler")
		os.Exit(1)
	}
	if switchConfigStagedRollout && !enableSwitchConfigCompiler {
		setupLog.Error(nil, "--switchconfig-staged-rollout requires --enable-switchconfig-compiler")
		os.Exit(1)
	}
	if observeOnly {
		disableProvisionsingServer = true
		setupLog.Info("observe-only mode disables the ZTP and ONIE provisioning server")
	}
	// Like --metrics-bind-address, "0" (the default) disables the server rather
	// than being handed to ListenAndServe, which would fail and exit the manager.
	if !disableProvisionsingServer && (httpServerAddr == "0" || httpServerAddr == "") {
		disableProvisionsingServer = true
		setupLog.Info("ZTP and ONIE provisioning server disabled; set --http-server-address to enable it")
	}
	var otherFeatures []string
	for name, on := range map[string]bool{
		"--observe-only=false": !observeOnly, "--enable-switchconfig-compiler": enableSwitchConfigCompiler,
		"--deliver-switchconfig": deliverSwitchConfig, "--allow-authoritative-vlans": allowAuthoritativeVLANs,
		"--allow-breakout": allowBreakout, "--allow-network-config": allowNetworkConfig, "--allow-host-config": allowHostConfig,
		"--allow-artifacts": allowArtifacts, "--allow-frr-migration": allowFRRMigration,
		"--allow-traffic-policy": allowTrafficPolicy, "--allow-redundancy": allowRedundancy,
		"--enable-switchlet-delivery":   enableSwitchletDelivery,
		"--switchconfig-staged-rollout": switchConfigStagedRollout,
		"--enable-intent-compiler":      enableIntentCompiler,
	} {
		if on {
			otherFeatures = append(otherFeatures, name)
		}
	}
	if err := enrollmentOpts.validateApprover(httpServerAddr != "0" && httpServerAddr != "", otherFeatures); err != nil {
		setupLog.Error(err, "invalid CSR approver configuration")
		os.Exit(1)
	}
	if enrollmentOpts.enabled && !disableProvisionsingServer && ztpMode != "generated" {
		setupLog.Error(nil, "--enable-enrollment requires --ztp-mode=generated: only generated scripts can carry a join token")
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	if enrollmentOpts.csrApprover {
		// The approver runs alone, under its own identity.
		if err := runCSRApprover(ctrl.GetConfigOrDie(), metricsServerOptions, probeAddr, enableLeaderElection, &enrollmentOpts); err != nil {
			setupLog.Error(err, "CSR approver failed")
			os.Exit(1)
		}
		return
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "7ada019f.sonic.k8c.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	// The intent CRDs are optional while the intent compiler is off: a
	// manager updated without them must still start, so nothing watches
	// Subnets unless the API server serves them.
	missingIntentCRDs, err := controller.MissingIntentCRDs(mgr.GetRESTMapper())
	if err != nil {
		setupLog.Error(err, "unable to check whether the intent CRDs are installed")
		os.Exit(1)
	}
	subnetCRD := !slices.Contains(missingIntentCRDs, "Subnet")
	// Every agent connection reads spec.paused of its Switch, without the
	// cache, before a call that can change the switch.
	switchutil.SetPauseReader(mgr.GetAPIReader())
	if err := checkIntentCRDs(enableIntentCompiler, missingIntentCRDs); err != nil {
		setupLog.Error(err, "the intent compiler cannot start")
		os.Exit(1)
	}
	if !subnetCRD {
		setupLog.Info("the Subnet CRD is not installed; Subnets are not watched")
	}

	if err := (&controller.SwitchReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Switch")
		os.Exit(1)
	}
	if err := (&controller.SwitchInterfaceReconciler{
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		ObserveOnly: observeOnly,
		// Only with delivery enabled is the admin state not written here.
		DeliverThroughSwitchConfig: deliverSwitchConfig,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SwitchInterface")
		os.Exit(1)
	}
	if err := (&controller.SwitchVLANReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		ObserveOnly:             observeOnly,
		AllowAuthoritativeVLANs: allowAuthoritativeVLANs,
		// Only with delivery enabled do VLANs stop being written here.
		DeliverThroughSwitchConfig: deliverSwitchConfig,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SwitchVLAN")
		os.Exit(1)
	}
	if err := (&controller.SwitchCredentialsReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SwitchCredentials")
		os.Exit(1)
	}
	if err := (&controller.SwitchPortBreakoutReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		ObserveOnly:   observeOnly,
		AllowBreakout: allowBreakout,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SwitchPortBreakout")
		os.Exit(1)
	}
	for _, kind := range []string{"Port", "BufferPool", "BufferProfile", "BufferPG", "BufferQueue", "PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer", "DHCPRelay", "FRRMigration", "ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding", "MLAG", "VXLANTunnel", "VLANVNI", "EVPNPeer", "EVPN"} {
		if err := (&controller.NetworkReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Kind: kind,
			ObserveOnly: observeOnly, AllowNetworkConfig: allowNetworkConfig,
			AllowFRRMigration:  allowFRRMigration,
			AllowTrafficPolicy: allowTrafficPolicy,
			AllowRedundancy:    allowRedundancy,
			// Only with delivery enabled do delivered kinds stop writing here.
			DeliverThroughSwitchConfig: deliverSwitchConfig,
			RecoveryOnSwitch:           switchConfigRecoveryOnSwitch,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create network controller", "controller", "Switch"+kind)
			os.Exit(1)
		}
	}
	for _, kind := range []string{"Management", "System"} {
		if err := (&controller.HostReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Kind: kind, ObserveOnly: observeOnly, AllowHostConfig: allowHostConfig,
			DeliverThroughSwitchConfig: deliverSwitchConfig}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create host controller", "controller", "Switch"+kind)
			os.Exit(1)
		}
	}
	// The result of the last check of the intent layer's admission policy,
	// shared by the intent compiler, the orphan sweeper and the monitor.
	productPolicy := &controller.ProductPolicyState{}
	var intentLock sync.Locker
	var policyChanged func(context.Context)
	if enableSwitchConfigCompiler {
		var delivery *controller.SwitchConfigDelivery
		if deliverSwitchConfig {
			delivery = &controller.SwitchConfigDelivery{Network: controller.NetworkReconciler{
				Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(),
				ObserveOnly: observeOnly, AllowNetworkConfig: allowNetworkConfig,
				AllowFRRMigration:  allowFRRMigration,
				AllowTrafficPolicy: allowTrafficPolicy,
				AllowRedundancy:    allowRedundancy,
				RecoveryOnSwitch:   switchConfigRecoveryOnSwitch,
			}, Host: controller.HostReconciler{
				Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(),
				ObserveOnly: observeOnly, AllowHostConfig: allowHostConfig,
			}, Ownership: switchConfigOwnership}
		}
		if err := (&controller.SwitchConfigReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Delivery: delivery, StagedRollout: switchConfigStagedRollout,
			WatchSubnets: subnetCRD}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "SwitchConfig")
			os.Exit(1)
		}
		if switchConfigStagedRollout {
			if err := (&controller.FabricRolloutReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), DeliversSwitchConfig: delivery != nil}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "FabricRollout")
				os.Exit(1)
			}
		}
		if enableIntentCompiler {
			intent := &controller.IntentCompiler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), DeliverThroughSwitchConfig: deliverSwitchConfig}
			var err error
			if intent.VLANMin, intent.VLANMax, err = parseUintRange(intentVLANRange); err != nil {
				setupLog.Error(err, "invalid --intent-vlan-range")
				os.Exit(1)
			}
			if intent.VNIMin, intent.VNIMax, err = parseUintRange(intentVNIRange); err != nil {
				setupLog.Error(err, "invalid --intent-vni-range")
				os.Exit(1)
			}
			if intentRouteTargetASN > 65535 {
				setupLog.Error(nil, "--intent-route-target-asn must be a two-octet ASN")
				os.Exit(1)
			}
			intent.RouteTargetASN = uint32(intentRouteTargetASN)
			intent.ReleaseGroup = intentReleaseGroup
			intent.ProductPolicy = productPolicy
			intentLock = intent.PortLock()
			if err := intent.SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "Intent")
				os.Exit(1)
			}
			policyChanged = intent.NotifyPolicyChanged
		}
	}
	if len(missingIntentCRDs) == 0 {
		// The orphan sweeper and the policy monitor run whether or not the
		// intent compiler is enabled: products whose intent object is gone
		// must not stay with marks that only the manager may remove.
		monitor := newIntentPolicyMonitor(mgr, intentReleaseGroup, productPolicy, policyChanged)
		if err := mgr.Add(monitor); err != nil {
			setupLog.Error(err, "unable to add the intent policy monitor")
			os.Exit(1)
		}
		if err := controller.SetupIntentOrphanSweeper(mgr, productPolicy, intentReleaseGroup, intentLock); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "IntentOrphans")
			os.Exit(1)
		}
	}
	switch {
	case enableIntentCompiler:
	case !subnetCRD:
		// Without the Subnet CRD there is no Subnet to finalize, and a watch
		// on it would keep the manager from starting.
		setupLog.Info("the Subnet CRD is not installed; the controller that finalizes Subnets while the intent compiler is disabled is skipped")
	default:
		// A Subnet that the intent compiler finalized must still be
		// deletable after the intent compiler was disabled. This controller
		// only reconciles Subnets that are being deleted and carry the
		// intent finalizer, and finalizes them as the intent compiler does
		// (releases and holds their SwitchVLANs, deletes their other
		// products).
		if err := (&controller.IntentDisabledSubnetReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ReleaseGroup: intentReleaseGroup}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "IntentDisabledSubnet")
			os.Exit(1)
		}
	}
	var enrollmentServer *enrollment.Server
	if enrollmentOpts.enabled {
		if err := (&controller.EnrollmentReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(),
			Namespace: enrollmentOpts.namespace, Window: enrollmentOpts.window,
			Recorder: mgr.GetEventRecorder("sonic-enrollment"),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Enrollment")
			os.Exit(1)
		}
		// The provisioning server creates CertificateSigningRequests for
		// unauthenticated callers; its identity must not be able to
		// approve them.
		if err := checkCannotApprove(context.Background(), mgr.GetConfig()); err != nil {
			setupLog.Error(err, "refusing to run enrollment")
			os.Exit(1)
		}
		if !disableProvisionsingServer {
			// The server answers only requests it created itself, which
			// kube-apiserver marks with its user name.
			self, err := selfUsername(context.Background(), mgr.GetConfig())
			if err != nil {
				setupLog.Error(err, "determining the provisioning server's user name")
				os.Exit(1)
			}
			rateLimit, err := enrollmentOpts.rateLimit()
			if err == nil {
				err = enrollment.ValidateCertificateLifetime(enrollmentOpts.certLifetime)
			}
			if err != nil {
				setupLog.Error(err, "invalid enrollment configuration")
				os.Exit(1)
			}
			enrollmentServer = enrollment.NewServer(mgr.GetClient(), mgr.GetAPIReader(), enrollment.Options{
				Namespace:           enrollmentOpts.namespace,
				Recorder:            mgr.GetEventRecorder("sonic-provisioning-server"),
				Requester:           self,
				RateLimit:           rateLimit,
				CertificateLifetime: enrollmentOpts.certLifetime,
			})
		}
	}
	// +kubebuilder:scaffold:builder
	if err := (&controller.ArtifactReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ObserveOnly: observeOnly, AllowArtifacts: allowArtifacts, MaxConcurrentReconciles: artifactConcurrency}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create artifact controller")
		os.Exit(1)
	}
	// The fleet rollout only writes SwitchArtifacts; it runs where the
	// manager acts on them, so that a rollout never waits for confirmations
	// that cannot come.
	if allowArtifacts && !observeOnly {
		if err := (&controller.ArtifactRolloutReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder("sonic-artifact-rollout")}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create artifact rollout controller")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if !disableProvisionsingServer {
		setupLog.Info("starting HTTP server")
		var ztpEnrollment *ztp.EnrollmentOptions
		if enrollmentServer != nil {
			ztpEnrollment, err = enrollmentOpts.ztpOptions(enrollmentServer, mgr.GetConfig().CAData, mgr.GetConfig().CAFile)
			if err != nil {
				setupLog.Error(err, "invalid enrollment configuration")
				os.Exit(1)
			}
		}
		provServer, err := setupProvisioningServer(httpServerAddr, onieImagesDir, onieConfigFile, ztpConfigFile, ztpMode, bootstrapControlKubeconfigFile, mgr.GetAPIReader(), ztpEnrollment, enrollmentServer)
		if err != nil {
			setupLog.Error(err, "unable to setup HTTP server")
			os.Exit(1)
		}

		go func() {
			serve := provServer.ListenAndServe
			if httpServerTLSCertFile != "" {
				serve = func() error { return provServer.ListenAndServeTLS(httpServerTLSCertFile, httpServerTLSKeyFile) }
			}
			if err := serve(); err != nil {
				setupLog.Error(err, "http server failed")
				os.Exit(1)
			}
		}()
	}
	setupLog.Info("starting manager", "version", version.Get().Version, "commit", version.Get().Commit)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func setupProvisioningServer(addr string, onieImagesDir string, onieConfigPath string, ztpConfigPath string, ztpMode string, bootstrapControlKubeconfigFile string, reader client.Reader, ztpEnrollment *ztp.EnrollmentOptions, enrollmentServer *enrollment.Server) (*http.Server, error) {
	of, err := os.Open(onieConfigPath)
	if err != nil {
		return nil, fmt.Errorf("unable to open onie config file: %w", err)
	}
	defer func() {
		if err := of.Close(); err != nil {
			setupLog.Error(err, "unable to close ONIE config file", "path", onieConfigPath)
		}
	}()

	var onieConf onie.Config
	if err := json.NewDecoder(of).Decode(&onieConf); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()

	switch ztpMode {
	case "templates":
		f, err := os.Open(ztpConfigPath)
		if err != nil {
			return nil, fmt.Errorf("unable to open ztp config file: %w", err)
		}
		defer func() {
			if err := f.Close(); err != nil {
				setupLog.Error(err, "unable to close ZTP config file", "path", ztpConfigPath)
			}
		}()
		var ztpConf ztp.Config
		if err := json.NewDecoder(f).Decode(&ztpConf); err != nil {
			return nil, err
		}
		ztp.Register(mux, ztpConf)
	case "configmap":
		ztp.RegisterConfigMap(mux, reader)
	case "generated":
		opts := ztp.GeneratedOptions{ControlKubeconfigFile: bootstrapControlKubeconfigFile, Enrollment: ztpEnrollment}
		if enrollmentServer != nil {
			// /ztp issues join tokens: it is limited like /enroll.
			opts.RateLimit = enrollmentServer.Limit
		}
		ztp.RegisterGenerated(mux, reader, opts)
	default:
		return nil, fmt.Errorf("unsupported ztp mode %q (supported: templates, configmap, generated)", ztpMode)
	}
	onie.Register(mux, onieImagesDir, onieConf)
	if enrollmentServer != nil {
		enrollmentServer.Register(mux)
	}

	srv := &http.Server{Addr: addr, Handler: mux}
	if enrollmentServer != nil {
		// With enrollment the server issues credentials to unauthenticated
		// clients, so a client that sends its headers or body slowly must
		// not hold a connection forever. There is no WriteTimeout: the
		// server also serves ONIE installer images, whose download may take
		// long. Without enrollment the server keeps its earlier settings.
		srv.ReadHeaderTimeout = 10 * time.Second
		srv.ReadTimeout = 30 * time.Second
		srv.IdleTimeout = 2 * time.Minute
	}
	return srv, nil
}

// parseUintRange parses min-max.
func parseUintRange(s string) (uint32, uint32, error) {
	lo, hi, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, fmt.Errorf("%q is not a min-max range", s)
	}
	a, err := strconv.ParseUint(lo, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%q is not a min-max range: %w", s, err)
	}
	b, err := strconv.ParseUint(hi, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%q is not a min-max range: %w", s, err)
	}
	return uint32(a), uint32(b), nil
}

// checkIntentCRDs refuses to start the intent compiler without all four
// intent CRDs: its watches on them would keep the manager from starting, with
// an error that does not name the cause.
func checkIntentCRDs(enabled bool, missing []string) error {
	if enabled && len(missing) > 0 {
		return fmt.Errorf("--enable-intent-compiler is set, but the API server does not serve the intent kinds %s (sonic.k8c.io/v1alpha1): install the intent CRDs (VPC, Subnet, VPCPeering, External) or unset the flag",
			strings.Join(missing, ", "))
	}
	return nil
}

// newIntentPolicyMonitor checks the admission policy that reserves the
// intent compiler's device objects for the manager (config/intent-products)
// once now, records the result in state and returns the monitor that checks
// it again every minute. The manager starts without the policy, but logs a
// warning, and every intent object reports ProductPolicy=False: without it,
// whoever may write device objects may change which ports are in a tenant's
// Subnet. It also lists the device objects with reserved names that the
// policy makes read-only.
func newIntentPolicyMonitor(mgr ctrl.Manager, group string, state *controller.ProductPolicyState, changed func(context.Context)) *controller.IntentPolicyMonitor {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	user, err := controller.ManagerUserName(ctx, mgr.GetClient())
	if err != nil {
		setupLog.Error(err, "WARNING: the manager's user name could not be determined; the admission policy of the intent layer is reported as not in force")
	}
	monitor := &controller.IntentPolicyMonitor{Reader: mgr.GetAPIReader(), User: user, ReleaseGroup: group, State: state, OnChange: changed}
	ctx = logf.IntoContext(ctx, setupLog)
	monitor.Check(ctx)
	if reserved, err := controller.ReservedNameObjects(ctx, mgr.GetAPIReader()); err != nil {
		setupLog.Error(err, "unable to list device objects with names reserved for the intent layer")
	} else if len(reserved) > 0 {
		setupLog.Info("WARNING: these device objects have names reserved for the intent layer (vpc-, subnet-, external-) but are not its products; "+
			"with the admission policy config/intent-products they are read-only to everybody but the manager, and only the release group may delete them: "+
			"recreate them under other names (see docs/usage/intent.md, Upgrading)", "objects", reserved)
	}
	return monitor
}
