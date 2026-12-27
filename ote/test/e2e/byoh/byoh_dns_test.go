package byoh

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

func TestRegistrationAddressType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		key    string
		want   string
		errMsg string
	}{
		{key: "192.0.2.3", want: "ip"},
		{key: "host3.example.test", want: "dns"},
		{key: "ip-10-0-54-24.us-west-1.compute.internal", want: "dns"},
		{key: "2001:db8::1", errMsg: "not a canonical IPv4 address"},
		// not a canonical IP, so it falls to the DNS classification
		{key: "10.0.0.256", want: "dns"},
		{key: "two words", errMsg: "not a valid DNS name"},
		{key: "", errMsg: "not a valid DNS name"},
		{key: "bad;name", errMsg: "not a valid DNS name"},
		// The DNS branch uses the RFC 1123 allow-list, not the SSH relay pattern:
		// port, zone and underscore forms are SSH endpoints, never ConfigMap keys.
		{key: "host3.example.test:22", errMsg: "not a valid DNS name"},
		{key: "host3%eth0", errMsg: "not a valid DNS name"},
		{key: "host_3.example.test", errMsg: "not a valid DNS name"},
		{key: "-leading-hyphen.example.test", errMsg: "not a valid DNS name"},
		{key: "trailing-hyphen.example.test-", errMsg: "not a valid DNS name"},
		{key: "host3..example.test", errMsg: "not a valid DNS name"},
	} {
		got, err := registrationAddressType(tc.key)
		if tc.errMsg != "" {
			require.Error(t, err, tc.key)
			require.Contains(t, err.Error(), tc.errMsg, tc.key)
			continue
		}
		require.NoError(t, err, tc.key)
		require.Equal(t, tc.want, got, tc.key)
	}
}

func TestNodeAddressMatchesDNSForms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entry corev1.NodeAddress
		want  string
		kind  string
		match bool
	}{
		{entry: corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: "host3.example.test"}, want: "host3.example.test", kind: "dns", match: true},
		{entry: corev1.NodeAddress{Type: corev1.NodeHostName, Address: "host3.example.test"}, want: "host3.example.test", kind: "dns", match: true},
		{entry: corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "host3.example.test"}, want: "host3.example.test", kind: "dns", match: false},
		{entry: corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "192.0.2.3"}, want: "192.0.2.3", kind: "ip", match: true},
		{entry: corev1.NodeAddress{Type: corev1.NodeHostName, Address: "192.0.2.3"}, want: "192.0.2.3", kind: "ip", match: false},
		{entry: corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: "192.0.2.3"}, want: "192.0.2.3", kind: "ip", match: false},
		{entry: corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: "other.test"}, want: "host3.example.test", kind: "dns", match: false},
		{entry: corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: "host3.example.test"}, want: "host3.example.test", kind: "", match: false},
	} {
		require.Equal(t, tc.match, nodeAddressMatches(tc.entry, tc.want, tc.kind), tc.entry.Type)
	}
}

func TestSelectedHostDNSName(t *testing.T) {
	t.Parallel()
	f, _ := lifecycleFixture(t)
	ip := f.address

	// without a Node there is no authority for a DNS name
	f.node = nil
	_, err := f.selectedHostDNSName()
	require.Error(t, err)

	// a Node without any DNS-form address is unusable
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "supplied-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}}}
	_, err = f.selectedHostDNSName()
	require.ErrorContains(t, err, "publishes no usable DNS name")

	// an InternalDNS entry is used directly
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "supplied-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: ip},
			{Type: corev1.NodeInternalDNS, Address: "host3.example.test"}}}}
	name, err := f.selectedHostDNSName()
	require.NoError(t, err)
	require.Equal(t, "host3.example.test", name)

	// a plain Hostname entry works when InternalDNS is absent
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "supplied-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: ip},
			{Type: corev1.NodeHostName, Address: "ip-host3.example.test"}}}}
	name, err = f.selectedHostDNSName()
	require.NoError(t, err)
	require.Equal(t, "ip-host3.example.test", name)

	// InternalDNS is the authoritative form: it wins over a lexicographically
	// earlier Hostname, which only serves as the fallback
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "supplied-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: ip},
			{Type: corev1.NodeInternalDNS, Address: "b.example.test"},
			{Type: corev1.NodeHostName, Address: "a.example.test"}}}}
	name, err = f.selectedHostDNSName()
	require.NoError(t, err)
	require.Equal(t, "b.example.test", name)

	// IP-shaped or pool-address values are never used as the alias
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "supplied-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: ip},
			{Type: corev1.NodeHostName, Address: ip},
			{Type: corev1.NodeInternalDNS, Address: "192.0.2.99"}}}}
	_, err = f.selectedHostDNSName()
	require.ErrorContains(t, err, "no usable DNS name")
}

// dnsLifecycleFixture extends the standard fixture: the live Node publishes the pool
// address as InternalIP and a DNS alias as InternalDNS, the way an Amazon EC2 BYOH
// Node reports its identities.
func dnsLifecycleFixture(t *testing.T) (*suppliedBYOHLifecycle, *fake.Clientset, string) {
	t.Helper()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	dns := "host3.example.test"

	node, err := client.CoreV1().Nodes().Get(ctx, f.node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	node.Labels[winc.WorkerRoleLabel] = ""
	node.Status.Addresses = append(node.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: dns})
	updated, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.node = updated.DeepCopy()
	return f, client, dns
}

// registrationNodeFixture builds the Node WMCO creates for a registration key: BYOH
// labelled, version annotated, Ready, and publishing the key under its own type.
func registrationNodeFixture(key, name string, uid types.UID) *corev1.Node {
	kind, err := registrationAddressType(key)
	if err != nil {
		panic(err)
	}
	addressType := corev1.NodeInternalDNS
	if kind == "ip" {
		addressType = corev1.NodeInternalIP
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			UID:         uid,
			Labels:      map[string]string{"kubernetes.io/os": "windows", byohLabel: "true", winc.WorkerRoleLabel: ""},
			Annotations: map[string]string{wmcoVersion: "test-version"},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: addressType, Address: key}},
			Conditions: []corev1.NodeCondition{{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func TestSetRegistrationKeyAliasGuards(t *testing.T) {
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()

	// Inserting the alias while the host is still a Node is refused: neither of
	// WMCO's two views may observe two live registrations. The live Node publishes
	// the alias too, so either the alias view or the pool-address view refuses.
	require.ErrorContains(t, f.setRegistrationKey(ctx, dns, true), "still registered as a Node")
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns], "the refused alias insertion must not change the live registration")
	require.False(t, f.mutated)

	// Mirror the deconfigured state: registration withdrawn and Node removed.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	delete(f.instances.Data, f.address)
	updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, f.instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated
	f.node = nil

	// The alias insertion succeeds and tracks both the live and cached registration.
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	current, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "username="+f.username, current.Data[dns])
	require.True(t, f.mutated)
	require.Equal(t, "username="+f.username, f.instances.Data[dns])

	// A WMCO Node carrying the alias blocks a further insertion of the same key.
	require.NoError(t, client.Tracker().Add(registrationNodeFixture(dns, "alias-node", "alias-node")))
	err = f.setRegistrationKey(ctx, dns, true)
	require.ErrorContains(t, err, fmt.Sprintf("still registered as a Node under %s", dns))

	// Removing the alias withdraws it from the live and cached registration. The
	// blocking Node served its assertion; WMCO removes it with its registration, so
	// it is gone before the deferred cleanup runs.
	require.NoError(t, f.setRegistrationKey(ctx, dns, false))
	current, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns])
	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "alias-node"))
	f.node = nil
	f.cleanupDeconfigured = true
	require.NoError(t, f.cleanup(ctx))
	released, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, released.Annotations[lifecycleOwner])
}

func TestSuppliedBYOHDNSCompleteLifecycle(t *testing.T) {
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	originalPool := f.pool.DeepCopy()

	derive, err := f.selectedHostDNSName()
	require.NoError(t, err)
	require.Equal(t, dns, derive, "the fixture Node must yield the fixture DNS alias")

	// Simulate WMCO: the pool-address Node disappears with its registration, and the
	// DNS registration gets a fresh Node that publishes both identities.
	dnsCount := 0
	currentDNSNode := ""
	deleteNode := func(name string) {
		err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", name)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances {
			return false, nil, nil
		}
		if cm.Data[f.address] == "" {
			deleteNode("supplied-node")
		} else {
			template := registrationNodeFixture(f.address, "supplied-node", "initial")
			if err := client.Tracker().Add(template); err != nil {
				t.Fatal(err)
			}
		}
		if cm.Data[dns] != "" {
			if currentDNSNode != "" {
				deleteNode(currentDNSNode)
			}
			dnsCount++
			name := fmt.Sprintf("dns-node-%d", dnsCount)
			node := registrationNodeFixture(dns, name, types.UID(name))
			node.Status.Addresses = append(node.Status.Addresses,
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: f.address})
			if err := client.Tracker().Add(node); err != nil {
				t.Fatal(err)
			}
			currentDNSNode = node.Name
		} else if currentDNSNode != "" {
			deleteNode(currentDNSNode)
			currentDNSNode = ""
		}
		return false, nil, nil
	})

	for _, stage := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"withdraw the pool-address registration", f.prepareForRegistration},
		{"register by DNS", func(ctx context.Context) error { return f.registerKey(ctx, dns) }},
		{"verify the DNS identity", func(ctx context.Context) error { return f.waitForDNSIdentity(ctx, dns) }},
		{"verify the hybrid overlay networks", func(ctx context.Context) error { return waitBYOHOverlayConfigured(ctx, f) }},
		{"deconfigure the DNS registration", func(ctx context.Context) error { return f.deconfigureKey(ctx, dns) }},
		{"re-register by DNS", func(ctx context.Context) error { return f.registerKey(ctx, dns) }},
		{"verify the re-registered DNS identity", func(ctx context.Context) error { return f.waitForDNSIdentity(ctx, dns) }},
		{"withdraw the DNS re-registration", func(ctx context.Context) error { return f.deconfigureKey(ctx, dns) }},
		{"release the reservation", func(ctx context.Context) error {
			f.cleanupDeconfigured = true
			return f.cleanup(ctx)
		}},
	} {
		require.NoError(t, stage.run(ctx), stage.name)
	}

	// Both registrations are gone, and the reservation released without touching the
	// reusable hosts or the Terraform-owned pool record.
	cm, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, cm.Data, 2, "only the two reusable registrations may remain")
	require.Empty(t, cm.Data[dns])
	require.Empty(t, cm.Data[f.address])
	require.Empty(t, cm.Annotations[lifecycleOwner])
	require.Equal(t, 2, dnsCount, "the DNS registration must have created two distinct Nodes")
	pool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, maps.Equal(pool.Data, originalPool.Data), "the Terraform-owned allocation record must be unchanged")
	require.Empty(t, pool.Annotations[lifecycleOwner])
}

func TestLifecycleDeconfiguredCommandParity(t *testing.T) {
	t.Parallel()
	// The deconfigured probe carries the proof list of the openshift-tests-private
	// case: every WMCO-managed service, and every directory WMCO leaves behind.
	for _, svc := range []string{"windows_exporter", "kubelet", "hybrid-overlay-node", "kube-proxy", "containerd", "windows-instance-config-daemon", "csi-proxy"} {
		require.Contains(t, lifecycleDeconfiguredCommand, svc)
	}
	for _, folder := range []string{`C:\k`, `C:\temp`, `C:\var\log`} {
		require.Contains(t, lifecycleDeconfiguredCommand, folder)
	}
	require.Contains(t, lifecycleDeconfiguredCommand, "BYOH_DECONFIGURED")
	// a leftover folder or a running service fails the probe instead of passing it
	require.Contains(t, lifecycleDeconfiguredCommand, "BYOH_FOLDER_PRESENT")
	require.Contains(t, lifecycleDeconfiguredCommand, "BYOH_SERVICE_RUNNING")
	// the WMCO-created HNS overlay networks must be gone, and their vEthernet
	// adapters are the equivalent proof when the HNS cmdlet is unavailable
	require.Contains(t, lifecycleDeconfiguredCommand, "Get-HnsNetwork")
	require.Contains(t, lifecycleDeconfiguredCommand, "*OVNKubernetesHybridOverlay*")
	require.Contains(t, lifecycleDeconfiguredCommand, "BYOH_HNS_PRESENT")
	require.Contains(t, lifecycleDeconfiguredCommand, "BYOH_ADAPTER_PRESENT")
	// no WMCO directory may exist at all, matching the original Get-Item probe
	require.Contains(t, lifecycleDeconfiguredCommand, "if(Test-Path -LiteralPath $p)")
}

func TestLifecycleOverlayConfiguredCommandParity(t *testing.T) {
	t.Parallel()
	// the configured-side counterpart of the case's HNS step: both OVN overlay
	// networks WMCO creates must be present while the host is configured
	require.Contains(t, lifecycleOverlayConfiguredCommand, "BaseOVNKubernetesHybridOverlayNetwork")
	require.Contains(t, lifecycleOverlayConfiguredCommand, "OVNKubernetesHybridOverlayNetwork")
	require.Contains(t, lifecycleOverlayConfiguredCommand, "BYOH_BASE_OVERLAY_MISSING")
	require.Contains(t, lifecycleOverlayConfiguredCommand, "BYOH_OVERLAY_MISSING")
	require.Contains(t, lifecycleOverlayConfiguredCommand, "BYOH_OVERLAY_ADAPTER_MISSING")
	// success matches the HostProcess transport marker
	require.Contains(t, lifecycleOverlayConfiguredCommand, "Write-Output 'BYOH_OK'")
}

func TestSuppliedBYOHHostRejectsNonPoolRegistrations(t *testing.T) {
	t.Parallel()
	f, _, _ := dnsLifecycleFixture(t)
	// The realistic poisoned shape: the spec withdrew the pool-address registration
	// and a failure left the alias behind, so the host is still registered to WMCO
	// under a key no pool record knows. Adoption must fail with the cause named.
	delete(f.pool.Annotations, lifecycleOwner)
	delete(f.instances.Annotations, lifecycleOwner)
	delete(f.instances.Data, f.address)
	f.instances.Data["leftover.example.test"] = "username=Administrator"
	_, _, _, err := suppliedHost(f.pool, f.instances, "jobid")
	require.Error(t, err, "a registration outside the supplied pool addresses must block adoption")
	require.Contains(t, err.Error(), "leftover.example.test is not a supplied pool address")
}

func TestSuppliedBYOHCleanupWithdrawsFailedAliasRegistration(t *testing.T) {
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()

	// Mirror the pool handoff state: the IP registration withdrawn, Node removed,
	// ready to register by DNS.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	delete(f.instances.Data, f.address)
	updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, f.instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated
	f.node = nil

	// The spec fails while the DNS registration is live: the Node exists again and
	// the alias key is the only registration of the host.
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	dnsNode := registrationNodeFixture(dns, "dns-node-failed", "dns-node-failed")
	dnsNode.Status.Addresses = append(dnsNode.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: f.address})
	require.NoError(t, client.Tracker().Add(dnsNode))
	f.node = dnsNode
	// WMCO removes the Node once the alias registration disappears.
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances {
			return false, nil, nil
		}
		if cm.Data[dns] == "" {
			if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "dns-node-failed"); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})

	// The deferred cleanup must fully unwind the alias state, not stall behind it.
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))

	// The host ends in the standard pool handoff shape: no registration of any
	// kind, no Node, reservation released, pool record untouched.
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns])
	require.Empty(t, current.Data[f.address])
	require.Empty(t, current.Annotations[lifecycleOwner])
	_, err = client.CoreV1().Nodes().Get(ctx, "dns-node-failed", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "WMCO must have removed the DNS-registered Node")
	require.Empty(t, f.registrationAliases, "the alias must be retired once withdrawn")
}

// mirrorDeconfiguredHandoff reproduces the pool's standard handoff shape in fake
// state: the pool-address registration withdrawn, the Node removed, nothing cached.
func mirrorDeconfiguredHandoff(t *testing.T, f *suppliedBYOHLifecycle, client *fake.Clientset) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	delete(f.instances.Data, f.address)
	updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, f.instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated
	f.node = nil
}

func TestCommittedUnconfirmedInsertIsReconciledAndReleased(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)

	// Every readback within the insertion fails for its whole bounded window: the
	// update commits, but the caller can only classify the outcome as uncertain.
	// The guard read passes; every readback in the bounded window fails.
	getCount := 0
	failReadbacks := true
	client.PrependReactor("get", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.GetAction).GetName() != suppliedInstances {
			return false, nil, nil
		}
		getCount++
		if failReadbacks && getCount > 1 {
			return true, nil, apierrors.NewServiceUnavailable("readback denied")
		}
		return false, nil, nil
	})
	require.Error(t, f.setRegistrationKey(ctx, dns, true), "an unconfirmable insertion must fail its caller")
	// The intent stays tracked and the cache keeps the last confirmed state: only
	// the guarded reconciliation may ever adopt the committed result.
	require.Contains(t, f.registrationAliases, dns)
	require.Empty(t, f.instances.Data[dns], "the unconfirmed insertion must not leak into the last confirmed cache")

	failReadbacks = false
	live, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "username="+f.username, live.Data[dns], "the write committed despite the unobtainable readback")
	require.Equal(t, f.owner, live.Annotations[lifecycleTeardown], "the committed insertion carried the non-adoptable marker")

	// The deferred cleanup reconciles the pending insertion under the ownership
	// guards, withdraws it, and releases: no state releases while the alias lives.
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns])
	require.Empty(t, current.Annotations[lifecycleOwner])
	require.Empty(t, current.Annotations[lifecycleTeardown], "a verified release must clear the non-adoptable marker")
	require.Empty(t, f.registrationAliases)
}

func TestNodeForAddressMatchesOneNodeWithBothDNSForms(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()

	// One Node publishing the alias as both InternalDNS and Hostname is a single
	// match, not an ambiguity.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	both := registrationNodeFixture(dns, "both-node", "both-1")
	both.Status.Addresses = append(both.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeHostName, Address: dns},
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: f.address})
	require.NoError(t, client.Tracker().Add(both))
	found, err := f.nodeForAddress(ctx, dns, "dns")
	require.NoError(t, err)
	require.NotNil(t, found)
	require.Equal(t, "both-node", found.Name)

	// Two distinct Nodes publishing the same alias are genuinely ambiguous.
	require.NoError(t, client.Tracker().Add(registrationNodeFixture(dns, "second-node", "second-1")))
	_, err = f.nodeForAddress(ctx, dns, "dns")
	require.ErrorContains(t, err, "ambiguous or non-BYOH Node")
}

func TestSuppliedBYOHCleanupWithdrawsPartialBootstrapAlias(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)

	// The alias insert happened, but the bootstrap never converged: no configured
	// host, no Node object, no tracked identity. The deferred cleanup must still
	// withdraw the key and prove the absence of any Node of this host.
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))

	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns], "the partial bootstrap alias must be withdrawn")
	require.Empty(t, current.Annotations[lifecycleOwner], "the reservation must release normally")
	require.True(t, f.hostTeardownProven, "the no-Node wait must count as positive teardown evidence")
	require.Empty(t, f.registrationAliases)
}

func TestSuppliedBYOHCleanupProofGate(t *testing.T) {
	t.Parallel()
	f, client, _ := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	// The handoff shape with positive teardown evidence, as adoption would set it.
	f.hostTeardownProven = true

	// A failing direct proof must fail the cleanup, keep the reservation, and
	// persist the refusal state for the next constructor.
	proofs := 0
	f.deconfiguredProof = func(context.Context) error {
		proofs++
		return errors.New("host still carries WMCO state")
	}
	f.mutated = true
	err := f.cleanup(ctx)
	require.Error(t, err, "a failing direct proof must fail the deferred cleanup")
	require.True(t, f.retainReservation)
	require.Equal(t, 1, proofs)
	for _, name := range []string{suppliedPool, suppliedInstances} {
		current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, getErr, name)
		require.Equal(t, f.owner, current.Annotations[lifecycleTeardown], name)
	}
	// The pool claim is untouched: the reservation stays held, not released.
	livePool, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, f.owner, livePool.Annotations[lifecycleOwner])

	// A later constructor of the same job refuses the marked reservation instead of
	// adopting an unproven host.
	delete(f.pool.Annotations, lifecycleOwner)
	delete(f.instances.Annotations, lifecycleOwner)
	_, _, _, err = suppliedHost(f.pool, f.instances, "jobid")
	require.ErrorContains(t, err, "marked for Terraform teardown")

	// The pass side: the proof runs once, then the reservation releases.
	f2, client2, _ := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f2, client2)
	f2.hostTeardownProven = true
	proofs2 := 0
	f2.deconfiguredProof = func(context.Context) error { proofs2++; return nil }
	f2.mutated = true
	require.NoError(t, f2.cleanup(ctx))
	require.Equal(t, 1, proofs2)
	require.True(t, f2.deconfiguredProofPassed)
	current, err := client2.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[lifecycleOwner])
}

func TestSuppliedBYOHCleanupSkipRequiresProvenTeardown(t *testing.T) {
	t.Parallel()
	f, client, _ := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f, client)

	// The keys are gone and no Node is cached, but nothing proved the teardown
	// under this attempt's control: the skip guard must not fire. The attempt also
	// never proved a configured host, so the bootstrap-tolerant path withdraws
	// without the configured-host prerequisite and PROVES the teardown positively:
	// no Node of the host remains in any view and nothing can schedule onto it.
	f.mutated = true
	require.False(t, f.hostTeardownProven)
	err := f.cleanup(context.Background())
	require.NoError(t, err, "the tolerant path must prove the absence instead of stranding on a missing Node identity")
	require.True(t, f.hostTeardownProven, "the no-Node wait must count as positive teardown evidence")

	// The proven absence releases the reservation: the pool claim is cleared.
	livePool, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(context.Background(), suppliedPool, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Empty(t, livePool.Annotations[lifecycleOwner], "the proven teardown must release the claim")
}

func TestEnsureHostDNSNameHandoffFallbacks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Live configured host: the alias comes from the Node's published addresses.
	f, client, dns := dnsLifecycleFixture(t)
	derived, err := f.ensureHostDNSName(ctx)
	require.NoError(t, err)
	require.Equal(t, dns, derived)
	require.NoError(t, f.persistDNSAlias(ctx, dns))
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, dns, livePool.Annotations[lifecycleDNSAlias], "the alias must persist for later attempts")

	// Deconfigured handoff with a trusted annotation: no bootstrap needed.
	f2, client2, dns2 := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f2, client2)
	live2, err := client2.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	live2.Annotations[lifecycleDNSAlias] = dns2
	updated2, err := client2.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, live2, metav1.UpdateOptions{})
	require.NoError(t, err)
	f2.pool = updated2
	derived2, err := f2.ensureHostDNSName(ctx)
	require.NoError(t, err)
	require.Equal(t, dns2, derived2)

	// Deconfigured handoff without an annotation: a temporary pool-address
	// bootstrap yields the alias and is withdrawn again before the DNS flow runs.
	f3, client3, dns := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f3, client3)
	bootstraps := 0
	client3.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances {
			return false, nil, nil
		}
		if cm.Data[f3.address] == "" {
			if err := client3.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "bootstrap-node"); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		} else {
			bootstraps++
			node := registrationNodeFixture(f3.address, "bootstrap-node", types.UID("bootstrap-node"))
			node.Status.Addresses = append(node.Status.Addresses,
				corev1.NodeAddress{Type: corev1.NodeInternalDNS, Address: dns})
			if err := client3.Tracker().Add(node); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})
	derived3, err := f3.ensureHostDNSName(ctx)
	require.NoError(t, err)
	require.Equal(t, dns, derived3)
	require.Equal(t, 1, bootstraps, "exactly one temporary bootstrap cycle")
	live3, err := client3.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, live3.Data[f3.address], "the temporary bootstrap must be withdrawn again")
	_, err = client3.CoreV1().Nodes().Get(ctx, "bootstrap-node", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the bootstrap Node must be gone after the derivation")
}

func TestAliasRemovalResumesAfterUncommittedWrite(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))

	// The deferred cleanup's removal write is refused before it lands: the live
	// ConfigMap is still the last confirmed state, the mutation stays pending, and
	// the cleanup fails without letting the unremoved alias leak out of the
	// confirmed cache.
	failUpdates := true
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap).Name == suppliedInstances && failUpdates {
			return true, nil, apierrors.NewServiceUnavailable("update refused")
		}
		return false, nil, nil
	})
	f.mutated = true
	err := f.cleanup(ctx)
	require.ErrorContains(t, err, "did not arrive")
	live, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "username="+f.username, live.Data[dns], "the refused removal must not reach the live state")
	require.Equal(t, "username="+f.username, f.instances.Data[dns], "the cache must keep the confirmed alias for the retry")
	require.Contains(t, f.registrationAliases, dns, "the pending removal stays tracked")

	// The cleanup retry proceeds under the ordinary guards, completes the removal,
	// proves the teardown by the wait, and releases.
	failUpdates = false
	require.NoError(t, f.cleanup(ctx))
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns])
	require.Empty(t, current.Annotations[lifecycleOwner])
	require.True(t, f.hostTeardownProven, "the retried withdrawal must prove the teardown")
}

func TestAliasRemovalToleratesReadbackBlip(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))

	// A committed removal whose first readback fails: registrationConfigMap read
	// passes, the setRegistration guard read passes, the first readback blips, the
	// bounded retry confirms the commit, and the withdrawal wait turns it into
	// positive teardown evidence.
	getCount := 0
	failReadback := true
	client.PrependReactor("get", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.GetAction).GetName() != suppliedInstances {
			return false, nil, nil
		}
		getCount++
		if failReadback && getCount == 3 {
			failReadback = false
			return true, nil, apierrors.NewServiceUnavailable("readback blip")
		}
		return false, nil, nil
	})
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))
	require.Empty(t, f.instances.Data[dns], "the retry-confirmed removal must be in the cache")
	require.Empty(t, f.registrationAliases)
	require.True(t, f.hostTeardownProven)
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns])
	require.Empty(t, current.Annotations[lifecycleOwner])
}

func TestFailedAliasTeardownRefusesLaterAdoption(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))

	// The withdrawal commits, but the identity-tracked Node wait fails: WMCO
	// replaced the Node under the same name mid-teardown.
	dnsNode := registrationNodeFixture(dns, "dns-node-teardown", "teardown-1")
	dnsNode.Status.Addresses = append(dnsNode.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: f.address})
	require.NoError(t, client.Tracker().Add(dnsNode))
	f.node = dnsNode
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances {
			return false, nil, nil
		}
		if cm.Data[dns] != "" {
			return false, nil, nil
		}
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "dns-node-teardown"); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		replacement := registrationNodeFixture(dns, "dns-node-teardown", "teardown-2")
		if err := client.Tracker().Add(replacement); err != nil {
			t.Fatal(err)
		}
		return false, nil, nil
	})

	f.mutated = true
	require.Error(t, f.cleanup(ctx), "the failed teardown must fail the cleanup")
	// The reservation stays held under the non-adoptable marker the insertion
	// stamped: the withdrawal never unpublishes it.
	live, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, live.Data[f.address])
	require.Equal(t, f.owner, live.Annotations[lifecycleTeardown])

	// The Node later disappears on its own; the next constructor must still refuse
	// the marked reservation with the cause named instead of adopting it as a
	// trusted retry handoff.
	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "dns-node-teardown"))
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	_, _, _, err = suppliedHost(livePool, live, "run")
	require.ErrorContains(t, err, "marked for Terraform teardown")
}

func TestReleaseUnmutatedClaim(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.claimed = true

	// A host received configured keeps its claim: the next same-job attempt either
	// adopts it or deconfigures it; an unmutated attempt must not unwind that.
	require.NoError(t, f.releaseUnmutatedClaim(ctx))
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, f.owner, livePool.Annotations[lifecycleOwner], "the received-configured claim must stay")

	// A host received in the released handoff shape is released back cleanly.
	mirrorDeconfiguredHandoff(t, f, client)
	f.hostTeardownProven = true
	require.NoError(t, f.releaseUnmutatedClaim(ctx))
	livePool, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, livePool.Annotations[lifecycleOwner], "the unmutated released-shape claim must release")
}

func TestCleanupSkipsProofAfterInSpecPass(t *testing.T) {
	t.Parallel()
	f, client, _ := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f, client)
	f.hostTeardownProven = true

	// waitBYOHDeconfigured sets the passed flag on its in-spec success; the
	// deferred cleanup must not repeat a passed proof and must release directly.
	proofs := 0
	f.deconfiguredProof = func(context.Context) error {
		proofs++
		return nil
	}
	f.deconfiguredProofPassed = true
	f.mutated = true
	require.NoError(t, f.cleanup(context.Background()))
	require.Zero(t, proofs, "a passed in-spec proof must not be repeated by cleanup")
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(context.Background(), suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[lifecycleOwner])
}

func TestExplicitReleaseMakesDeferredClaimHandlingNoop(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	f.claimed = true
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))

	// A successful spec's explicit cleanup released everything: the deferred
	// claim handling must be a no-op instead of an authority failure against the
	// already-cleared annotations.
	require.False(t, f.claimed, "the confirmed release must discharge the claim")
	require.NoError(t, f.releaseUnmutatedClaim(ctx))
	require.False(t, f.claimed)
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[lifecycleOwner], "the no-op must not re-claim anything")
}

func TestFailedNodeRemovalWaitKeepsAliasAndNodeIdentity(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	stuck := registrationNodeFixture(dns, "dns-node-stuck", "stuck-1")
	stuck.Status.Addresses = append(stuck.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: f.address})
	require.NoError(t, client.Tracker().Add(stuck))
	f.node = stuck
	// The first DNS cycle's proof passed; the second cycle must invalidate it.
	f.hostTeardownProven = true
	proofs := 0
	f.deconfiguredProof = func(context.Context) error {
		proofs++
		return nil
	}
	f.deconfiguredProofPassed = true
	f.mutated = true

	// WMCO replaces the Node under the same name: the identity-tracked removal
	// wait fails after the withdrawal committed.
	replaced := registrationNodeFixture(dns, "dns-node-stuck", "stuck-2")
	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "dns-node-stuck"))
	require.NoError(t, client.Tracker().Add(replaced))

	err := f.cleanup(ctx)
	require.Error(t, err, "the failed Node-removal wait must fail the cleanup")
	// Nothing was released, the alias stays tracked for the retry, and the stale
	// teardown evidence and passed proof are invalidated so the retry gates the
	// release again.
	require.Contains(t, f.registrationAliases, dns)
	require.Equal(t, "dns-node-stuck", f.node.Name, "the Node identity must survive for the retry")
	require.False(t, f.hostTeardownProven)
	require.False(t, f.deconfiguredProofPassed)
	live, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, live.Data[dns], "the withdrawal nonetheless committed")
	require.Equal(t, f.owner, live.Annotations[lifecycleOwner], "the reservation must stay held")
	_ = replaced

	// The Node then disappears on its own: the cleanup retry waits out the
	// identity-tracked removal, retires the alias, re-runs the direct proof, and
	// releases.
	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "dns-node-stuck"))
	require.NoError(t, f.cleanup(ctx))
	require.Empty(t, f.registrationAliases)
	require.True(t, f.hostTeardownProven)
	require.Equal(t, 1, proofs, "the deferred cleanup must re-run the invalidated proof before releasing")
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[lifecycleOwner])
}

func TestWithdrawalReadbackExitsPromptlyOnCancellation(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f, client)
	require.NoError(t, f.setRegistrationKey(context.Background(), dns, true))

	// The guard read passes; every readback fails while the parent context expires
	// after one second. The reads run under a bounded child context, so the call
	// exits at the cancellation instead of spinning to the wall-clock cutoff.
	getCount := 0
	failReadbacks := true
	client.PrependReactor("get", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.GetAction).GetName() != suppliedInstances {
			return false, nil, nil
		}
		getCount++
		if failReadbacks && getCount > 1 {
			return true, nil, apierrors.NewServiceUnavailable("readback denied")
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	err := f.setRegistrationKey(ctx, dns, false)
	elapsed := time.Since(start)
	require.Error(t, err, "a canceled withdrawal must not report success")
	require.Less(t, elapsed, 6*time.Second, "cancellation must exit promptly instead of spinning: %s", elapsed)
	require.Contains(t, err.Error(), "context deadline exceeded")
	require.Contains(t, f.registrationAliases, dns, "the unresolved removal stays tracked")
}

func TestFirstDestructiveWriteStampsNonAdoptableMarker(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	// A proof-gated lifecycle stamps the marker with its very first write: the
	// pool-address withdrawal in prepareForRegistration.
	f.deconfiguredProof = func(context.Context) error { return nil }

	// WMCO replaces the Node under the same name while the withdrawal write lands:
	// the removal commits, the identity-tracked removal wait then fails on the UID.
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances || cm.Data[f.address] != "" {
			return false, nil, nil
		}
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", f.node.Name); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		if err := client.Tracker().Add(registrationNodeFixture(f.address, f.node.Name, "initial-replacement")); err != nil {
			t.Fatal(err)
		}
		return false, nil, nil
	})

	err := f.deconfigure(ctx)
	require.Error(t, err, "the failed Node-removal wait must fail the withdrawal")

	live, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Empty(t, live.Data[f.address], "the pool-address withdrawal committed")
	require.Equal(t, f.owner, live.Annotations[lifecycleTeardown],
		"the first destructive write must persist the non-adoptable marker")

	// The deferred cleanup fails on the replaced Node and the reservation stays
	// held under the marker. The cleanup runs under a bounded context here: the
	// tolerant no-Node wait is the correct production behavior for a Node that
	// WMCO will remove eventually, and the unit test only proves the failure and
	// retention, not the patience.
	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cleanupCancel()
	f.mutated = true
	require.Error(t, f.cleanup(cleanupCtx))
	livePool, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, f.owner, livePool.Annotations[lifecycleOwner])

	// Once the Node disappears on its own, a later constructor still refuses the
	// unverified host instead of adopting it as a trusted retry handoff.
	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", f.node.Name))
	_, _, _, err = suppliedHost(livePool, live, "run")
	require.ErrorContains(t, err, "marked for Terraform teardown")
}

func TestWithdrawnAliasDeltaMustBeExact(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	// The last confirmed cache and the live state still agree; the alias is in play
	// and tracked.
	f.registrationAliases = []string{dns}

	// A foreign actor removes the alias entry and tampers with a reusable host's
	// registration before the deferred cleanup runs. The cleanup must refuse the
	// live state instead of adopting the drift: the later release comparison would
	// compare against the tampered snapshot.
	tampered := f.instances.DeepCopy()
	delete(tampered.Data, dns)
	tampered.Data["192.0.2.2"] = "username=meddler"
	updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, tampered, metav1.UpdateOptions{})
	require.NoError(t, err)

	err = f.withdrawRegistration(ctx, dns)
	require.ErrorContains(t, err, "changed beyond the withdrawn alias")
	require.Equal(t, "username=Administrator", f.instances.Data["192.0.2.2"],
		"the refusal must not adopt the tampered reusable entry into the cache")
	_ = updated

	// The same refusal applies to annotation drift with an otherwise clean delta.
	f2, client2, dns2 := dnsLifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f2, client2)
	f2.registrationAliases = []string{dns2}
	annotated := f2.instances.DeepCopy()
	annotated.Annotations["intruder"] = "value"
	updated2, err := client2.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, annotated, metav1.UpdateOptions{})
	require.NoError(t, err)
	err = f2.withdrawRegistration(ctx, dns2)
	require.ErrorContains(t, err, "annotations changed")
	_ = updated2
}

func TestUnlabelledLateBootstrapNodeIsWaitedOutNotAborted(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	// The alias was withdrawn but a late bootstrap surfaced a Node of the host
	// without the BYOH label: teardown evidence, not an abort, and never adopted.
	f.registrationAliases = []string{dns}
	late := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "late-node",
			UID:    "late-1",
			Labels: map[string]string{"kubernetes.io/os": "windows"},
		},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalDNS, Address: dns},
			{Type: corev1.NodeInternalIP, Address: f.address},
		}},
	}
	require.NoError(t, client.Tracker().Add(late))
	lists := 0
	client.PrependReactor("list", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		lists++
		if lists == 2 {
			// WMCO finishes the teardown after the first observation: by the next
			// view the Node is gone.
			if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "late-node"); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})

	f.mutated = true
	require.NoError(t, f.cleanup(ctx), "the unlabelled Node must be waited out, not abort the cleanup")
	require.Nil(t, f.node, "the unlabelled teardown Node must not be adopted")
	require.True(t, f.hostTeardownProven)
	require.Empty(t, f.registrationAliases)
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[lifecycleOwner])
}

func TestPendingAliasReconcileRefusesForeignValue(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)

	// An insertion was attempted but never confirmed: the alias is tracked and the
	// last confirmed cache predates it, while a foreign value sits at the key. The
	// reconciliation must compare the live state against the intended write, so a
	// registration this attempt never wrote is refused and left untouched.
	f.registrationAliases = []string{dns}
	crafted := f.instances.DeepCopy()
	crafted.Data[dns] = "username=meddler"
	crafted.Annotations[lifecycleOwner] = f.owner
	crafted.Annotations[lifecycleTeardown] = f.owner
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, crafted, metav1.UpdateOptions{})
	require.NoError(t, err)

	err = f.withdrawRegistration(ctx, dns)
	require.ErrorContains(t, err, "changed beyond this attempt's pending mutation")
	// The foreign registration is left exactly as the foreign actor wrote it.
	current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, "username=meddler", current.Data[dns], "the mismatched alias must be left untouched")
	require.NotContains(t, f.instances.Data, dns, "the refused delta must not leak into the cache")
	require.Contains(t, f.registrationAliases, dns, "the unresolved alias stays tracked")
}

func TestPendingAliasReconcileRequiresTeardownMarker(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)

	// A pending, unconfirmed insertion whose live state carries the right username
	// and the right owner but no teardown marker: every alias insertion writes the
	// marker in the same update as the alias, so its absence means the state is not
	// this attempt's. The withdrawal refuses and the live state is not touched.
	f.registrationAliases = []string{dns}
	crafted := f.instances.DeepCopy()
	crafted.Data[dns] = "username=" + f.username
	crafted.Annotations[lifecycleOwner] = f.owner
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, crafted, metav1.UpdateOptions{})
	require.NoError(t, err)

	err = f.withdrawRegistration(ctx, dns)
	require.ErrorContains(t, err, "lacks this attempt's teardown marker")
	current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, "username="+f.username, current.Data[dns], "the withdrawal must not update the ConfigMap on refusal")
	require.NotContains(t, current.Annotations, lifecycleTeardown, "the refusal must not write the marker either")
	require.Contains(t, f.registrationAliases, dns, "the unresolved alias stays tracked")
}

func TestCleanupWithdrawsFailedBootstrapWithoutConfiguredHost(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.claimed = true

	// The attempt registered the pool address but the bootstrap never converged:
	// no Node exists and the configured probe fails. The cleanup must withdraw the
	// registration without the configured-host prerequisite and prove the teardown
	// by the absence of any Node of the host.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	f.node = nil
	f.checkHost = func(context.Context, string) (string, error) { return "", errors.New("host not configured") }
	f.mutated = true
	require.False(t, f.hostConfiguredProven)

	require.NoError(t, f.cleanup(ctx), "the failed bootstrap must unwind without a configured-host prerequisite")
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[f.address], "the failed bootstrap registration must be withdrawn")
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, livePool.Annotations[lifecycleOwner], "the proven absence must release the claim")
	require.True(t, f.hostTeardownProven)
}

func TestDeconfigureKeyRefusesForeignDelta(t *testing.T) {
	t.Parallel()
	f, client, _ := dnsLifecycleFixture(t)
	ctx := context.Background()

	// The pool-address key is gone from the live state, but a reusable host's
	// registration was tampered with alongside the withdrawal: the deconfiguration
	// must refuse the live snapshot instead of adopting the drift.
	tampered := f.instances.DeepCopy()
	delete(tampered.Data, f.address)
	tampered.Data["192.0.2.2"] = "username=meddler"
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, tampered, metav1.UpdateOptions{})
	require.NoError(t, err)

	err = f.deconfigureKey(ctx, f.address)
	require.ErrorContains(t, err, "changed beyond the withdrawn")
	require.Equal(t, "username=Administrator", f.instances.Data["192.0.2.2"],
		"the refusal must not adopt the tampered reusable entry into the cache")
}

func TestLifecycleDeconfiguredCommandFailsOnHNSEnumerationError(t *testing.T) {
	t.Parallel()
	// Any HNS enumeration error must fail the probe instead of passing as an
	// absence proof: a partial result can omit a leftover OVN network, so the
	// error may not be gated on the returned-network count.
	require.Contains(t, lifecycleDeconfiguredCommand, "-ErrorVariable +ev")
	require.Contains(t, lifecycleDeconfiguredCommand, "BYOH_HNS_ERROR")
	require.Contains(t, lifecycleDeconfiguredCommand, "if($ev.Count -gt 0){Write-Output 'BYOH_HNS_ERROR';exit 1}")
	require.NotContains(t, lifecycleDeconfiguredCommand, "$nets.Count -eq 0 -and $ev.Count -gt 0")
}

func TestAliasThatIsAPoolKeyIsRejected(t *testing.T) {
	t.Parallel()
	f, client, _ := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)

	// A DNS alias equal to a reusable host's registration key must never be
	// written: it would overwrite another pool host's registration and read back
	// as confirmed.
	err := f.setRegistrationKey(ctx, "192.0.2.2", true)
	require.ErrorContains(t, err, "another pool host's registration key")
	current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, "username=Administrator", current.Data["192.0.2.2"], "the reusable registration must be untouched")
}

func TestWaitForNoHostNodeUsesOneSnapshotPerPoll(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	mirrorDeconfiguredHandoff(t, f, client)
	f.registrationAliases = []string{dns}

	lists := 0
	client.PrependReactor("list", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		lists++
		return false, nil, nil
	})
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))
	// The teardown wait proves absence from a single Node-list snapshot per
	// certification: both address views are evaluated against it. The
	// address-aware workload guard takes one fresh Node list of its own per
	// poll, so the completing iteration performs exactly two lists: one guard
	// pass and the certification snapshot that served both views.
	require.Equal(t, 2, lists, "both address views must be evaluated against one Node-list certification snapshot")
}

func TestSilentWithdrawalReconcilesPendingPoolInsertion(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.claimed = true

	// The temporary pool-address bootstrap committed but its readback expired:
	// the live ConfigMap carries this attempt's write while the last confirmed
	// cache predates it -- the cache must lack the key the live state has.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	f.node = nil
	tampered := f.instances.DeepCopy()
	tampered.Data[f.address] = "username=" + f.username
	tampered.Annotations[lifecycleOwner] = f.owner
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, tampered, metav1.UpdateOptions{})
	require.NoError(t, err)
	delete(f.instances.Data, f.address)
	require.NotContains(t, f.instances.Data, f.address)

	f.mutated = true
	require.False(t, f.hostConfiguredProven)
	require.NoError(t, f.cleanup(ctx), "the tolerant cleanup must reconcile the pending pool insertion and withdraw it")
	current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Empty(t, current.Data[f.address], "the reconciled insertion must be withdrawn")

	// A foreign delta is still refused: nothing is adopted that this attempt did
	// not write.
	f2, client2 := lifecycleFixture(t)
	foreign := f2.instances.DeepCopy()
	foreign.Data[f2.address] = "username=meddler"
	foreign.Annotations[lifecycleOwner] = f2.owner
	_, err = client2.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, foreign, metav1.UpdateOptions{})
	require.NoError(t, err)
	delete(f2.instances.Data, f2.address)
	require.NotContains(t, f2.instances.Data, f2.address)
	err = f2.withdrawRegistrationSilent(ctx, f2.address)
	require.ErrorContains(t, err, "changed beyond this attempt's pending insertion")

	// On a proof-gated lifecycle the pool-address insertion stamps this attempt's
	// teardown marker: the reconcile accepts the write carrying exactly that
	// marker, and refuses a missing or foreign marker -- neither is this
	// attempt's write.
	for _, tc := range []struct {
		name   string
		marker string
		want   string
	}{{
		name:   "expected marker reconciles",
		marker: "run:attempt",
		want:   "",
	}, {
		name:   "missing marker is refused",
		marker: "",
		want:   "changed beyond this attempt's pending insertion",
	}, {
		name:   "foreign marker is refused",
		marker: "otherjob:attempt",
		want:   "changed beyond this attempt's pending insertion",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f3, client3 := lifecycleFixture(t)
			f3.deconfiguredProof = func(context.Context) error { return nil }
			require.NoError(t, client3.CoreV1().Nodes().Delete(ctx, f3.node.Name, metav1.DeleteOptions{}))
			f3.node = nil
			pending := f3.instances.DeepCopy()
			pending.Data[f3.address] = "username=" + f3.username
			pending.Annotations[lifecycleOwner] = f3.owner
			if tc.marker != "" {
				pending.Annotations[lifecycleTeardown] = tc.marker
			}
			_, err := client3.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, pending, metav1.UpdateOptions{})
			require.NoError(t, err)
			delete(f3.instances.Data, f3.address)
			require.NotContains(t, f3.instances.Data, f3.address)
			err = f3.withdrawRegistrationSilent(context.Background(), f3.address)
			if tc.want == "" {
				require.NoError(t, err, "the exact intended write must reconcile and withdraw")
				current, getErr := client3.CoreV1().ConfigMaps(winc.WMCONamespace).Get(context.Background(), suppliedInstances, metav1.GetOptions{})
				require.NoError(t, getErr)
				require.Empty(t, current.Data[f3.address])
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestWaitForNoHostNodeMatchesDNSPoolAddressView(t *testing.T) {
	t.Parallel()
	// A DNS-typed reservation publishes its pool address as InternalDNS, never as
	// an InternalIP: a hard-coded IP view for the pool address would declare the
	// host Node-free while the Node still exists.
	f, client := lifecycleFixtureWithAddressType(t, "dns")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := f.waitForNoHostNode(ctx, "alias3.example.test")
	require.Error(t, err, "a Node publishing the DNS-typed pool address must keep the wait running")
	require.Contains(t, err.Error(), "was confirmed absent")

	current, getErr := client.CoreV1().Nodes().Get(context.Background(), f.node.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.NotEmpty(t, current.Name, "the Node must still exist")
}

func TestAliasWithdrawalResolvesNodeThroughPoolView(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	f.noWorkloadsPollInterval = 5 * time.Millisecond
	f.noWorkloadsPollTimeout = 100 * time.Millisecond
	ctx := context.Background()
	alias := "alias3.example.test"

	// A confirmed alias registration: cache and live agree.
	confirmed := f.instances.DeepCopy()
	confirmed.Data[alias] = "username=" + f.username
	confirmed.Annotations[lifecycleOwner] = f.owner
	updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, confirmed, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	// The Node publishes only its pool InternalIP, never the alias, and the
	// attempt tracked no Node identity: only the pool-address view can expose
	// the bound workload to the guard.
	f.node = nil
	bound := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bound", Namespace: "test"}, Spec: corev1.PodSpec{NodeName: "supplied-node"}}
	require.NoError(t, client.Tracker().Add(bound))

	err = f.setRegistrationKey(ctx, alias, false)
	require.ErrorContains(t, err, "selected host has active workload test/bound")
}

func TestCommittedWithdrawalIsReconciledWhenReadbackExpired(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// The pool-address withdrawal of the initial registration committed while its
	// readback expired: the live state lacks the key and carries the owner stamp
	// the write always makes, while the cache predates the write entirely --
	// exactly the state the resume must adopt instead of refusing forever.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	f.node = nil
	committed := f.instances.DeepCopy()
	delete(committed.Data, f.address)
	committed.Annotations[lifecycleOwner] = f.owner
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, committed, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, f.withdrawRegistrationSilent(ctx, f.address), "this attempt's committed withdrawal must be reconciled, not refused")
	require.NotContains(t, f.instances.Data, f.address, "the reconciled live state must be adopted into the cache")
	require.Equal(t, f.owner, f.instances.Annotations[lifecycleOwner])

	// A proof-gated lifecycle's withdrawal also stamps the teardown marker: the
	// reconcile accepts that write, and refuses a missing or foreign marker --
	// neither is this attempt's write.
	for _, tc := range []struct {
		name   string
		marker string
		want   string
	}{{
		name:   "expected marker reconciles",
		marker: "run:attempt",
		want:   "",
	}, {
		name:   "foreign marker is refused",
		marker: "other:attempt",
		want:   "refusing the live state",
	}, {
		name:   "missing marker is refused",
		marker: "",
		want:   "refusing the live state",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f, client := lifecycleFixture(t)
			// The cache carries this attempt's confirmed proof-gated write: the
			// owner and teardown stamps a proof-gated lifecycle's writes carry.
			confirmed := f.instances.DeepCopy()
			confirmed.Annotations[lifecycleOwner] = f.owner
			confirmed.Annotations[lifecycleTeardown] = f.owner
			updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, confirmed, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.instances = updated
			require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
			f.node = nil

			committed := updated.DeepCopy()
			delete(committed.Data, f.address)
			if tc.marker == "" {
				delete(committed.Annotations, lifecycleTeardown)
			} else {
				committed.Annotations[lifecycleTeardown] = tc.marker
			}
			_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, committed, metav1.UpdateOptions{})
			require.NoError(t, err)

			f.deconfiguredProof = func(context.Context) error { return nil }
			err = f.withdrawRegistrationSilent(ctx, f.address)
			if tc.want == "" {
				require.NoError(t, err)
				require.NotContains(t, f.instances.Data, f.address)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestUnmutatedReleaseRunsWiredProof(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.claimed = true
	mirrorDeconfiguredHandoff(t, f, client)
	f.hostTeardownProven = true

	// The handoff host's cleanliness is unproven until the wired proof runs: a
	// passing proof releases the claim.
	proofs := 0
	f.deconfiguredProof = func(context.Context) error {
		proofs++
		return nil
	}
	require.NoError(t, f.releaseUnmutatedClaim(ctx))
	require.Equal(t, 1, proofs, "the unmutated release must run the wired proof exactly once")
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, livePool.Annotations[lifecycleOwner], "the proven-clean unmutated claim must release")

	// A failing proof retains the reservation under a teardown marker instead of
	// releasing an unproven host.
	f2, client2 := lifecycleFixture(t)
	f2.claimed = true
	mirrorDeconfiguredHandoff(t, f2, client2)
	f2.hostTeardownProven = true
	f2.deconfiguredProof = func(context.Context) error { return errors.New("containerd directory still present") }
	err = f2.releaseUnmutatedClaim(ctx)
	require.ErrorContains(t, err, "deconfiguration proof failed")
	livePool2, getErr := client2.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, f2.owner, livePool2.Annotations[lifecycleOwner], "the unproven unmutated claim must stay")
	require.Equal(t, f2.owner, livePool2.Annotations[lifecycleTeardown], "the refusal must be persisted for later constructors")
}

func TestReleaseRefusesForeignTeardownMarker(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// A teardown marker stamped on the live pool ConfigMap after this attempt's
	// last confirmed state is foreign drift: the release must refuse instead of
	// clearing it.
	marked := f.pool.DeepCopy()
	marked.Annotations[lifecycleTeardown] = "other:attempt"
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, marked, metav1.UpdateOptions{})
	require.NoError(t, err)
	err = f.releaseOwnership(ctx)
	require.ErrorContains(t, err, "pool ownership or allocation changed during cleanup; refusing release")

	// The same guard protects the instances ConfigMap.
	f2, client2 := lifecycleFixture(t)
	mirrorDeconfiguredHandoff(t, f2, client2)
	markedInstances := f2.instances.DeepCopy()
	markedInstances.Annotations[lifecycleTeardown] = "other:attempt"
	_, err = client2.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, markedInstances, metav1.UpdateOptions{})
	require.NoError(t, err)
	err = f2.releaseOwnership(ctx)
	require.ErrorContains(t, err, "instances ownership or registration changed during cleanup; refusing release")
}

func TestOverlayConfiguredCommandFallbackRequiresBothNetworks(t *testing.T) {
	t.Parallel()
	// The adapter fallback runs only where the HNS cmdlet is unavailable; it must
	// still prove both overlay networks distinctly -- a single non-NAT adapter
	// is not evidence that Base and main overlays both exist.
	require.Contains(t, lifecycleOverlayConfiguredCommand, "BYOH_BASE_OVERLAY_ADAPTER_MISSING")
	require.Contains(t, lifecycleOverlayConfiguredCommand, "BYOH_OVERLAY_ADAPTER_MISSING")
	// The main-overlay match must not be satisfied by the Base adapter's name.
	require.Contains(t, lifecycleOverlayConfiguredCommand, "-notlike '*Base*'")
	// The HNS branch keeps its exact two-network check.
	require.Contains(t, lifecycleOverlayConfiguredCommand, "'BaseOVNKubernetesHybridOverlayNetwork'")
	require.Contains(t, lifecycleOverlayConfiguredCommand, "'OVNKubernetesHybridOverlayNetwork'")
}

func TestWorkloadPageCurlArgsAreBounded(t *testing.T) {
	t.Parallel()
	// A blackholed pod IP must cost one bounded probe, not an unbounded hang
	// that outlives the poll budget and the spec deadline.
	args := workloadPageCurlArgs("192.0.2.50")
	require.Contains(t, args, "--connect-timeout")
	require.Contains(t, args, "--max-time")
	require.Contains(t, args, "192.0.2.50:80")
}

func TestSetRegistrationKeyRefusesForeignTeardownMarker(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// Another writer stamped a teardown marker after this attempt's last
	// confirmed state: the write must refuse instead of overwriting it.
	tampered := f.instances.DeepCopy()
	tampered.Annotations[lifecycleTeardown] = "other:attempt"
	_, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, tampered, metav1.UpdateOptions{})
	require.NoError(t, err)

	err = f.setRegistrationKey(ctx, f.address, false)
	require.ErrorContains(t, err, "registration set or ownership changed; refusing update")
}

func TestWaitForNoHostNodeRefusesBoundWorkloadWhileNodeExists(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	f.noWorkloadsPollInterval = 5 * time.Millisecond
	f.noWorkloadsPollTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// The Node of the host still exists AND a workload is bound to it: the
	// guard must refuse the withdrawal path instead of certifying absence from
	// a Node list taken before the guard ran.
	bound := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bound", Namespace: "test"}, Spec: corev1.PodSpec{NodeName: f.node.Name}}
	require.NoError(t, client.Tracker().Add(bound))

	err := f.waitForNoHostNode(ctx, f.address)
	require.ErrorContains(t, err, "selected host has active workload test/bound")
}

func TestCleanupRequiresConfiguredProbeForReceivedHost(t *testing.T) {
	jobID := "11111111-2222-4333-8444-555555555555"
	t.Setenv("JOB_SPEC", `{"prowjobid":"`+jobID+`"}`)
	_, client := lifecycleFixture(t)
	ctx := context.Background()

	// A previous attempt of this job leaves the host registered with a live
	// Node: this attempt adopts it configured without ever registering it.
	pool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	instances, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	previous := jobID + ":earlier-attempt"
	pool.Annotations[lifecycleOwner] = previous
	instances.Annotations[lifecycleOwner] = previous
	address := "192.0.2.3"
	pool.Data[address] = strings.Replace(pool.Data[address], "status: available", "status: allocated", 1)
	pool.Data[address] = strings.Replace(pool.Data[address], "test-id: ", "test-id: "+previous, 1)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, pool, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)

	f, err := newSuppliedBYOHLifecycle(ctx, client.CoreV1())
	require.NoError(t, err)
	require.True(t, f.hostConfiguredReceived, "a host adopted with a Ready Node over its registration is received configured")

	// The spec fails before any registration of its own (the 44099 shape), and
	// the configured-state probe is unreachable: the cleanup must refuse
	// through the probe, not silently withdraw the received registration.
	f.checkHost = func(context.Context, string) (string, error) {
		return "", errors.New("configured-state probe unreachable")
	}
	f.mutated = true
	err = f.cleanup(ctx)
	require.ErrorContains(t, err, "host configured-state check failed")
	current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.NotEmpty(t, current.Data[f.address], "the received registration must survive the refused cleanup")
}

func TestReceivedConfiguredIsSpentAfterDeconfigure(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.hostConfiguredReceived = true

	// The attempt deconfigures the host itself: the received-configured state
	// is spent, so a later failed bootstrap of the same attempt still reaches
	// the probe-tolerant withdrawal instead of getting stranded behind the
	// configured-host prerequisite.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	require.NoError(t, f.prepareForRegistration(ctx))
	require.False(t, f.hostConfiguredReceived, "a successful deconfigure must spend the received-configured state")

	// With no configured proof and no received state, the cleanup takes the
	// probe-tolerant path and finishes.
	f.mutated = true
	require.NoError(t, f.cleanup(ctx))
	current, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[f.address])
}

func TestReleaseResumesAfterCommittedInstancesRelease(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// The instances release committed while its response was lost: the live
	// ConfigMap is in the released shape (owner and teardown cleared) while the
	// cached snapshot still carries them, and the pool release never ran. The
	// retry must adopt its own committed release and finish the pool release.
	mirrorDeconfiguredHandoff(t, f, client)
	stamped := f.instances.DeepCopy()
	stamped.Annotations[lifecycleOwner] = f.owner
	stamped.Annotations[lifecycleTeardown] = f.owner
	updated, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, stamped, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated
	f.claimed = true
	released := updated.DeepCopy()
	delete(released.Annotations, lifecycleOwner)
	delete(released.Annotations, lifecycleTeardown)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, released, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, f.releaseOwnership(ctx))
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, livePool.Annotations[lifecycleOwner], "the pool release must finish after the adopted instances release")
	require.False(t, f.claimed)
}

func TestConstructorRollsBackPoolClaimOnTransferFailure(t *testing.T) {
	jobID := "11111111-2222-4333-8444-555555555555"
	t.Setenv("JOB_SPEC", `{"prowjobid":"`+jobID+`"}`)
	_, client := lifecycleFixture(t)
	ctx := context.Background()

	// A previous attempt of this job owns both ConfigMaps while the host is
	// still registered: the constructor claims the pool first, so the later
	// instances ownership transfer failing must not strand the claim.
	pool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	instances, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	address := "192.0.2.3"
	previous := jobID + ":earlier-attempt"
	pool.Annotations[lifecycleOwner] = previous
	instances.Annotations[lifecycleOwner] = previous
	pool.Data[address] = strings.Replace(pool.Data[address], "status: available", "status: allocated", 1)
	pool.Data[address] = strings.Replace(pool.Data[address], "test-id: ", "test-id: "+previous, 1)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, pool, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)

	// Every update of the instances ConfigMap fails from here: the ownership
	// transfer cannot complete, so no lifecycle is returned and the pool claim
	// must roll itself back to the pre-claim shape.
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap).Name == suppliedInstances {
			return true, nil, errors.New("instances update lost")
		}
		return false, nil, nil
	})

	f, err := newSuppliedBYOHLifecycle(ctx, client.CoreV1())
	require.Error(t, err)
	require.Nil(t, f, "no lifecycle may escape a failed constructor")

	livePool, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, previous, livePool.Annotations[lifecycleOwner], "the pool claim must roll back to the previous owner")
	require.Contains(t, livePool.Data[address], "test-id: "+previous, "the allocation record must be restored")
}

func TestDeconfiguredCommandFailsAnyHNSEnumerationError(t *testing.T) {
	t.Parallel()
	// Any HNS enumeration error must fail the deconfiguration probe: a partial
	// result that omits a leftover OVN network may not certify a clean host.
	require.Contains(t, lifecycleDeconfiguredCommand, "if($ev.Count -gt 0){Write-Output 'BYOH_HNS_ERROR';exit 1}")
	require.NotContains(t, lifecycleDeconfiguredCommand, "$nets.Count -eq 0 -and $ev.Count -gt 0",
		"the enumeration error must not be gated on the result count")
}

func TestWaitForNoHostNodeRefusesWorkloadOnAddressResolvedNode(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	f.noWorkloadsPollInterval = 5 * time.Millisecond
	f.noWorkloadsPollTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// No identity is tracked, but a Node publishes the host's pool address and
	// a workload is bound to it: the address-aware guard must refuse instead of
	// letting the absence scan certify a host that still runs a workload.
	f.node = nil
	bound := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bound", Namespace: "test"}, Spec: corev1.PodSpec{NodeName: "supplied-node"}}
	require.NoError(t, client.Tracker().Add(bound))

	err := f.waitForNoHostNode(ctx, f.address)
	require.ErrorContains(t, err, "selected host has active workload test/bound")
}

func TestTolerantCleanupWaitsByNodeIdentity(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// A failed bootstrap left a tracked Node identity that WMCO has not removed
	// yet: the tolerant cleanup must wait by identity (reset), which names the
	// Node and its UID in the failure, instead of the address scan that only
	// proves absence through the address views.
	require.False(t, f.hostConfiguredProven)
	require.False(t, f.hostConfiguredReceived)
	f.mutated = true
	err := f.cleanup(ctx)
	require.ErrorContains(t, err, "WMCO did not remove Node", "the identity-tracked wait must refuse while the Node object exists")

	// The silent withdrawal ran before the wait: the registration is gone even
	// though the release did not proceed.
	current, getErr := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Empty(t, current.Data[f.address])
}

func TestReleaseRefusesForeignDNSAlias(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// A foreign change to the recorded DNS alias after this attempt's last
	// confirmed snapshot must not survive the release: a later DNS attempt
	// would register the wrong host.
	mirrorDeconfiguredHandoff(t, f, client)
	livePool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	livePool.Annotations[lifecycleDNSAlias] = "foreign.example.test"
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, livePool, metav1.UpdateOptions{})
	require.NoError(t, err)

	err = f.releaseOwnership(ctx)
	require.ErrorContains(t, err, "pool ownership or allocation changed during cleanup; refusing release")
}
