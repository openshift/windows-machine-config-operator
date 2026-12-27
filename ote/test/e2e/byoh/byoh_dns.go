package byoh

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	exutil "github.com/openshift/origin/test/extended/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

// lifecycleDNSAlias is the trusted record of the reserved host's DNS alias, carried
// on the pool annotation so it survives the standard pool handoff: a later attempt
// of the same job that adopts the deconfigured host has no Node to read the alias
// from anymore.
const lifecycleDNSAlias = "windowsmachineconfig.openshift.io/byoh-lifecycle-dns-alias"

// lifecycleDeconfiguredCommand is the inverse of lifecycleConfiguredCommand and
// carries the deconfiguration proof the openshift-tests-private case used, verified
// host-directly instead of through bastion SSH: none of WMCO's services may be
// running, and none of the directories WMCO creates may remain. C:\k absence
// subsumes the containerd and cni directories the configured check requires.
// lifecycleDeconfiguredCommand is the inverse of lifecycleConfiguredCommand and
// carries the deconfiguration proof the Polarion case expects, verified host-directly
// instead of through bastion SSH: none of WMCO's services may be running, none of the
// WMCO-created HNS overlay networks may remain (the case expects only the Windows nat
// network; the adapter state is the fallback proof when the HNS cmdlet is unavailable),
// and none of the directories WMCO creates may remain. C:\k absence subsumes the
// containerd and cni directories the configured check requires.
const lifecycleDeconfiguredCommand = `$ProgressPreference='SilentlyContinue';
$names=@('windows_exporter','kubelet','hybrid-overlay-node','kube-proxy','containerd','windows-instance-config-daemon','csi-proxy');
foreach($n in $names){$svc=Get-Service -Name $n -ErrorAction SilentlyContinue;if($null -ne $svc -and $svc.Status -eq 'Running'){Write-Output 'BYOH_SERVICE_RUNNING';exit 1}};
if(Get-Command Get-HnsNetwork -ErrorAction SilentlyContinue){
  $ev=@();
  $nets=@(Get-HnsNetwork -ErrorAction SilentlyContinue -ErrorVariable +ev 2>$null);
  if($ev.Count -gt 0){Write-Output 'BYOH_HNS_ERROR';exit 1};
  $bad=$nets | Where-Object {$_.Name -like '*OVNKubernetesHybridOverlay*'};
  if($bad){Write-Output 'BYOH_HNS_PRESENT';exit 1}
}else{
  $extra=Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object {$_.Name -like 'vEthernet*' -and $_.Name -ne 'vEthernet (nat)'};
  if($extra){Write-Output 'BYOH_ADAPTER_PRESENT';exit 1}
};
foreach($p in @('C:\k','C:\temp','C:\var\log')){if(Test-Path -LiteralPath $p){Write-Output 'BYOH_FOLDER_PRESENT';exit 1}};
Write-Output 'BYOH_DECONFIGURED'`

// waitBYOHDeconfigured polls the reserved host until its deconfiguration is proven
// directly: no WMCO service running and none of the WMCO directories left behind.
// The check uses the direct transport so it also works after the Node is gone.
func waitBYOHDeconfigured(ctx context.Context, lifecycle *suppliedBYOHLifecycle) error {
	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		output, err := lifecycle.checkHostDirect(ctx, lifecycleDeconfiguredCommand)
		if err != nil {
			e2e.Logf("BYOH DNS: direct deconfiguration check failed: %v", err)
			return false, nil
		}
		if strings.TrimSpace(output) != "BYOH_DECONFIGURED" {
			e2e.Logf("BYOH DNS: host is not yet deconfigured: %s", strings.TrimSpace(output))
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("host deconfiguration was not proven: %w", err)
	}
	// A passed proof must not be repeated by the deferred cleanup.
	lifecycle.deconfiguredProofPassed = true
	return nil
}

// lifecycleOverlayConfiguredCommand proves the hybrid overlay half of the configured
// state through the HostProcess transport, so no SSH is involved while the Node
// exists: the case's Get-HnsNetwork before-state must show both OVN overlay networks
// WMCO creates. When the HNS cmdlet is unavailable on the host, the overlay is proven
// by its vEthernet adapters instead.
const lifecycleOverlayConfiguredCommand = `$ProgressPreference='SilentlyContinue';
if(Get-Command Get-HnsNetwork -ErrorAction SilentlyContinue){
  $found=@(Get-HnsNetwork -ErrorAction SilentlyContinue | ForEach-Object {$_.Name});
  $base=[bool]($found -contains 'BaseOVNKubernetesHybridOverlayNetwork');
  $overlay=[bool]($found -contains 'OVNKubernetesHybridOverlayNetwork');
  if(-not $base){Write-Output 'BYOH_BASE_OVERLAY_MISSING';exit 1};
  if(-not $overlay){Write-Output 'BYOH_OVERLAY_MISSING';exit 1}
}else{
  $names=@(Get-NetAdapter -ErrorAction SilentlyContinue | ForEach-Object {$_.Name});
  $base=[bool]($names | Where-Object {$_ -like '*BaseOVNKubernetesHybridOverlayNetwork*'});
  $main=[bool]($names | Where-Object {$_ -like '*OVNKubernetesHybridOverlayNetwork*' -and $_ -notlike '*Base*'});
  if(-not $base){Write-Output 'BYOH_BASE_OVERLAY_ADAPTER_MISSING';exit 1};
  if(-not $main){Write-Output 'BYOH_OVERLAY_ADAPTER_MISSING';exit 1}
};
Write-Output 'BYOH_OK'`

// waitBYOHOverlayConfigured polls the configured host until both hybrid overlay
// networks are proven present. It runs through the HostProcess transport, which needs
// the live Node and keeps the check entirely off SSH.
func waitBYOHOverlayConfigured(ctx context.Context, lifecycle *suppliedBYOHLifecycle) error {
	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		if _, err := lifecycle.checkHost(ctx, lifecycleOverlayConfiguredCommand); err != nil {
			e2e.Logf("BYOH DNS: hybrid overlay not proven on the configured host yet: %v", err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("the hybrid overlay networks were not present on the configured host: %w", err)
	}
	e2e.Logf("BYOH DNS: hybrid overlay networks proven present on host %s", lifecycle.address)
	return nil
}

// persistDNSAlias records the derived alias on the pool annotation with the same
// readback discipline as the registration writes: the annotation is the only alias
// authority that survives the deconfigured pool handoff.
func (f *suppliedBYOHLifecycle) persistDNSAlias(ctx context.Context, dnsName string) error {
	if f.pool.Annotations[lifecycleDNSAlias] == dnsName {
		return nil
	}
	marked := f.pool.DeepCopy()
	if marked.Annotations == nil {
		marked.Annotations = map[string]string{}
	}
	marked.Annotations[lifecycleDNSAlias] = dnsName
	updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, marked, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	if updated.UID != f.pool.UID || !maps.Equal(updated.Data, f.pool.Data) || updated.Annotations[lifecycleDNSAlias] != dnsName {
		return fmt.Errorf("DNS alias annotation update was not confirmed")
	}
	f.pool = updated
	return nil
}

// ensureHostDNSName obtains the trusted DNS alias for the DNS registration under
// every handoff shape: from the live Node while the host is configured, from the
// pool annotation when an earlier attempt already derived it, or -- only on a
// deconfigured same-job handoff with no annotation yet -- through a temporary
// bootstrap by the trusted pool address, reading the alias from that Node and
// withdrawing the bootstrap again before the DNS flow proceeds.
func (f *suppliedBYOHLifecycle) ensureHostDNSName(ctx context.Context) (string, error) {
	if f.node != nil && f.node.Name != "" {
		return f.selectedHostDNSName()
	}
	if alias := f.pool.Annotations[lifecycleDNSAlias]; alias != "" && alias != f.address {
		// Only a DNS-typed alias is usable: an IP-shaped value would degrade the
		// registration to the IP flow, so it is treated as absent and the bootstrap
		// below re-derives a proper alias.
		if kind, err := registrationAddressType(alias); err == nil && kind == "dns" {
			e2e.Logf("BYOH DNS: using the trusted alias %s recorded by an earlier attempt", alias)
			return alias, nil
		}
	}
	// The host arrived deconfigured from a same-job handoff and no earlier attempt
	// recorded the alias: bootstrap once by the pool address, read the Node's
	// published DNS identity, then withdraw the bootstrap again.
	e2e.Logf("BYOH DNS: host %s arrived without a Node; deriving the alias through a temporary pool-address bootstrap", f.address)
	if err := f.register(ctx); err != nil {
		return "", fmt.Errorf("temporary pool-address bootstrap for the alias derivation failed: %w", err)
	}
	alias, err := f.selectedHostDNSName()
	if err != nil {
		return "", fmt.Errorf("the bootstrap Node did not yield a DNS alias: %w", err)
	}
	if err := f.deconfigure(ctx); err != nil {
		return "", fmt.Errorf("withdrawing the temporary pool-address bootstrap failed: %w", err)
	}
	return alias, nil
}

// workloadPageCurlArgs builds the in-cluster probe of the workload's page. The
// curl is bounded by --connect-timeout and --max-time: the poll deadline cannot
// interrupt an exec already blocked on the transport, so a blackholed pod IP
// must cost one bounded probe, not an unbounded hang that outlives the poll
// budget and even the spec deadline.
func workloadPageCurlArgs(podIP string) []string {
	return []string{"curl", "-s", "--connect-timeout", "5", "--max-time", "10", net.JoinHostPort(podIP, "80")}
}

// waitForWorkloadPage polls the workload's page over the cluster network until the
// listener actually serves it: a Running pod's HTTP listener can come up
// measurably after the container reports ready, and readiness alone must not fail
// the workload-works proof on that race.
func waitForWorkloadPage(oc *exutil.CLI, podIP string) (string, error) {
	var page string
	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 2*time.Minute, true, func(context.Context) (bool, error) {
		out, curlErr := winc.ExecInPod(oc, winc.WMCONamespace, winc.WMCODeployment, workloadPageCurlArgs(podIP)...)
		if curlErr != nil || !strings.Contains(out, "Windows Container Web Server") {
			return false, nil
		}
		page = out
		return true, nil
	})
	if err != nil {
		return "", fmt.Errorf("the Windows workload page was not served within the bounded wait: %w", err)
	}
	return page, nil
}

// selectedHostDNSName derives the resolvable DNS name of the reserved host from the
// Node it is currently configured as. It must run before the initial registration is
// withdrawn: the Node's published addresses are the only authority for the name
// Amazon EC2 reports for the instance, and the DNS alias registration reuses exactly
// that name. InternalDNS is preferred, falling back to the plain Hostname address a
// kubelet without a cloud provider publishes.
func (f *suppliedBYOHLifecycle) selectedHostDNSName() (string, error) {
	if f.node == nil || f.node.Name == "" {
		return "", fmt.Errorf("cannot derive a DNS name without the selected Node")
	}
	// InternalDNS is the authoritative form; the plain Hostname a kubelet without
	// a cloud provider publishes is the fallback. The groups are preferred in that
	// order regardless of lexicographic order, and sorted within each group so the
	// pick is deterministic.
	var internalDNS, hostnames []string
	for _, address := range f.node.Status.Addresses {
		switch address.Type {
		case corev1.NodeInternalDNS:
			internalDNS = append(internalDNS, address.Address)
		case corev1.NodeHostName:
			hostnames = append(hostnames, address.Address)
		}
	}
	slices.Sort(internalDNS)
	slices.Sort(hostnames)
	for _, names := range [][]string{internalDNS, hostnames} {
		for _, name := range names {
			// The DNS registration must differ from the pool address and must not
			// be an IP literal, or the case would silently degrade to the IP flow.
			if name == f.address || net.ParseIP(name) != nil {
				continue
			}
			if _, err := registrationAddressType(name); err != nil {
				continue
			}
			return name, nil
		}
	}
	published := strings.Join(append(slices.Clone(internalDNS), hostnames...), ", ")
	return "", fmt.Errorf("selected Node %s publishes no usable DNS name for a DNS registration: %s", f.node.Name, published)
}

// assertDNSNodeIsSelectedHost proves the DNS-registered Node is the reserved host:
// it must publish the DNS registration as one of its DNS addresses and the reserved
// pool address as its InternalIP. A DNS registration of any other instance fails
// here instead of passing the case against a foreign host.
func (f *suppliedBYOHLifecycle) assertDNSNodeIsSelectedHost(node *corev1.Node, dnsName string) error {
	dnsMatch, ipMatch := false, false
	for _, address := range node.Status.Addresses {
		if nodeAddressMatches(address, dnsName, "dns") {
			dnsMatch = true
		}
		if nodeAddressMatches(address, f.address, "ip") {
			ipMatch = true
		}
	}
	if !dnsMatch {
		return fmt.Errorf("Node %s does not publish %s as a DNS address", node.Name, dnsName)
	}
	if !ipMatch {
		return fmt.Errorf("Node %s does not publish the reserved address %s as its InternalIP: the DNS registration resolved to a different host", node.Name, f.address)
	}
	// The case expects the worker role to be applied to the DNS-registered Node.
	if _, worker := node.Labels[winc.WorkerRoleLabel]; !worker {
		return fmt.Errorf("Node %s does not carry the worker role label", node.Name)
	}
	return nil
}

// waitForDNSIdentity waits for the DNS-registered Node to publish both of the
// reserved host's identities. kubelet populates Node addresses progressively, so
// the identity cross-check gets its own bounded wait after the registration
// converges Ready.
func (f *suppliedBYOHLifecycle) waitForDNSIdentity(ctx context.Context, dnsName string) error {
	if err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		node, err := f.core.Nodes().Get(ctx, f.node.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if node.UID != f.node.UID {
			return false, fmt.Errorf("selected Node was replaced while verifying its addresses")
		}
		if err := f.assertDNSNodeIsSelectedHost(node, dnsName); err != nil {
			e2e.Logf("BYOH DNS: waiting for the DNS identity on Node %s: %v", node.Name, err)
			return false, nil
		}
		f.node = node
		return true, nil
	}); err != nil {
		return fmt.Errorf("DNS registration %s did not converge on the reserved host %s: %w", dnsName, f.address, err)
	}
	e2e.Logf("BYOH DNS: registration %s resolved to the reserved host %s", dnsName, f.address)
	return nil
}
