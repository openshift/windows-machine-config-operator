package winc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// dualFixture mirrors the exact duplicate-registration window: the reserved host
// registered under both its pool address and its recorded DNS alias, converged,
// with this job's teardown marker in place.
func dualFixture(t *testing.T) (*suppliedBYOHLifecycle, *fake.Clientset, string) {
	t.Helper()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	f.duplicateRegistration = true

	instances, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	instances.Data[dns] = "username=" + f.username
	instances.Annotations[lifecycleOwner] = f.owner
	instances.Annotations[lifecycleTeardown] = f.owner
	updated, err := client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	pool, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	pool.Annotations[lifecycleDNSAlias] = dns
	updatedPool, err := client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, pool, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.pool = updatedPool
	return f, client, dns
}

func TestSuppliedBYOHHostAcceptsDualRegistrationWindow(t *testing.T) {
	t.Parallel()
	f, _, dns := dualFixture(t)
	jobID := "run"

	// The exact dual shape is adoptable: both keys live, the alias recorded on the
	// pool, the marker this job's.
	selected, _, _, err := suppliedHost(f.pool, f.instances, jobID)
	require.NoError(t, err, "the dual-registration window must be adoptable")
	require.Equal(t, f.address, selected)

	// A missing marker refuses: no state this job produced can lack it.
	noMarker := f.instances.DeepCopy()
	delete(noMarker.Annotations, lifecycleTeardown)
	_, _, _, err = suppliedHost(f.pool, noMarker, jobID)
	require.ErrorContains(t, err, "is not a supplied pool address")

	// A foreign marker refuses.
	foreignMarker := f.instances.DeepCopy()
	foreignMarker.Annotations[lifecycleTeardown] = "otherjob:attempt"
	_, _, _, err = suppliedHost(f.pool, foreignMarker, jobID)
	require.ErrorContains(t, err, "marked for Terraform teardown")

	// An alias the pool never recorded refuses: the live key is not the recorded
	// one, so the marker shape does not hold.
	strayAlias := f.instances.DeepCopy()
	delete(strayAlias.Data, dns)
	strayAlias.Data["stray.example.test"] = "username=" + f.username
	_, _, _, err = suppliedHost(f.pool, strayAlias, jobID)
	require.ErrorContains(t, err, "marked for Terraform teardown")

	// The pool key withdrawn (alias-only leftover) refuses: that is a failed
	// cleanup state, not the dual window.
	aliasOnly := f.instances.DeepCopy()
	delete(aliasOnly.Data, f.address)
	_, _, _, err = suppliedHost(f.pool, aliasOnly, jobID)
	require.ErrorContains(t, err, "marked for Terraform teardown")
}

func TestDuplicateModeInsertsAliasWhileHostIsLive(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()

	// Without the mode, the insertion is refused while the host is a Node under
	// its pool address: two live registrations must not be created casually.
	err := f.setRegistrationKey(ctx, dns, true)
	require.ErrorContains(t, err, "still registered as a Node")

	// In duplicate mode the same insertion is the point of the case.
	f.duplicateRegistration = true
	require.NoError(t, f.setRegistrationKey(ctx, dns, true))
	current, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "username="+f.username, current.Data[dns], "both registrations must be live")
	require.Equal(t, "username="+f.username, current.Data[f.address])
	require.Contains(t, f.registrationAliases, dns)
}

func TestDuplicateRegistrationConvergesOnExistingNode(t *testing.T) {
	t.Parallel()
	f, client, dns := dnsLifecycleFixture(t)
	ctx := context.Background()
	f.duplicateRegistration = true
	f.checkHost = func(context.Context, string) (string, error) { return "BYOH_OK", nil }

	// WMCO treats two records of one host as one host: adding the alias key
	// while the pool-address bootstrap is the visible Ready Node converges on
	// that same Node -- no re-bootstrap, no UID replacement. The duplicate
	// registration must accept the retained identity instead of demanding a
	// fresh one.
	require.NoError(t, f.registerKey(ctx, dns))
	require.Equal(t, f.initialUID, f.node.UID,
		"the duplicate registration must converge on the existing Ready Node without re-bootstrapping it")
	// Both registrations are live simultaneously.
	current, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, current.Data[dns])
	require.NotEmpty(t, current.Data[f.address])
}

func TestSilentWithdrawalKeepsNodeAndOrdering(t *testing.T) {
	t.Parallel()
	f, client, dns := dualFixture(t)
	ctx := context.Background()
	f.checkHost = func(context.Context, string) (string, error) { return "BYOH_OK", nil }

	// The pool-address withdrawal is silent: the Node survives it because the DNS
	// registration holds the host.
	require.NoError(t, f.withdrawRegistrationSilent(ctx, f.address))
	current, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[f.address])
	require.NotEmpty(t, current.Data[dns])
	node, err := client.CoreV1().Nodes().Get(ctx, f.node.Name, metav1.GetOptions{})
	require.NoError(t, err, "the DNS registration must hold the Node through the silent withdrawal")
	require.Equal(t, f.node.UID, node.UID)

	// The DNS withdrawal is the full one: the Node goes with it and the release
	// follows the standard handoff shape.
	nodeName := f.node.Name
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name == suppliedInstances && cm.Data[dns] == "" {
			if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", nodeName); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})
	f.mutated = true
	f.hostTeardownProven = false
	require.NoError(t, f.deconfigureKey(ctx, dns))
	f.cleanupDeconfigured = true
	require.NoError(t, f.cleanup(ctx))
	released, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, released.Data[dns])
	require.Empty(t, released.Data[f.address])
	require.Empty(t, released.Annotations[lifecycleOwner])
	require.Empty(t, released.Annotations[lifecycleTeardown], "a verified release must clear the marker")
	require.Empty(t, f.registrationAliases)
}

func TestDuplicateCleanupUnwindsInOrder(t *testing.T) {
	t.Parallel()
	f, client, dns := dualFixture(t)
	ctx := context.Background()
	f.checkHost = func(context.Context, string) (string, error) { return "BYOH_OK", nil }
	f.mutated = true
	// The real flow tracks the alias from its insertion; the hand-built dual state
	// needs the same bookkeeping or the cleanup would have no alias to unwind.
	f.registrationAliases = []string{dns}

	// WMCO replaces the Node while the alias withdrawal's removal wait runs: the
	// cleanup must fail there -- after unwinding the pool key.
	nodeName := f.node.Name
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances || cm.Data[dns] != "" {
			return false, nil, nil
		}
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", nodeName); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		replacement := registrationNodeFixture(dns, nodeName, "replaced-1")
		replacement.Status.Addresses = append(replacement.Status.Addresses,
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: f.address})
		if err := client.Tracker().Add(replacement); err != nil {
			t.Fatal(err)
		}
		return false, nil, nil
	})

	require.Error(t, f.cleanup(ctx), "the failed alias teardown must fail the cleanup")
	// The pool key was silently withdrawn first: without it the retry's alias
	// wait could never converge. The alias removal itself committed, and the
	// alias stays tracked for the retry because its removal was never proven.
	current, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[f.address], "the duplicate cleanup must unwind the pool key first")
	require.Empty(t, current.Data[dns], "the committed alias removal stays out of the live state")
	require.Contains(t, f.registrationAliases, dns, "the unproven alias removal stays tracked")
	require.Equal(t, f.owner, current.Annotations[lifecycleOwner], "the failed cleanup must retain the reservation")

	// The Node disappears on its own: the retry completes the alias withdrawal,
	// proves the teardown, and releases.
	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", f.node.Name))
	require.NoError(t, f.cleanup(ctx))
	released, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, released.Data[dns])
	require.Empty(t, released.Annotations[lifecycleOwner])
	require.Empty(t, f.registrationAliases)
}

func TestDualCleanupReconcilesPendingAliasBeforePoolWithdrawal(t *testing.T) {
	t.Parallel()
	f, client, dns := dualFixture(t)
	ctx := context.Background()

	// The alias write committed but its readback expired: the live ConfigMap
	// carries the alias while the last confirmed cache does not, and the alias
	// stays tracked for the cleanup. Without the pre-withdrawal reconcile, the
	// pool-key withdrawal's data-equality guard rejects the live alias and the
	// cleanup wedges before the alias withdrawal can run.
	delete(f.instances.Data, dns)
	f.registrationAliases = []string{dns}

	// WMCO removes the Node once every registration key is withdrawn; the fake
	// client needs that removal for the alias withdrawal's wait to converge.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))
	f.node = nil

	f.mutated = true
	require.NoError(t, f.cleanup(ctx), "the pending alias insertion must be reconciled before the pool-key withdrawal")
	current, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[dns], "the alias registration must be withdrawn")
	require.Empty(t, current.Data[f.address], "the pool-address registration must be withdrawn")
	require.Empty(t, current.Annotations[lifecycleOwner], "the reservation must be released")
}

func TestDualCleanupRefusesForeignPendingAlias(t *testing.T) {
	t.Parallel()
	f, client, dns := dualFixture(t)
	ctx := context.Background()

	// A foreign teardown marker on the live alias is not this attempt's
	// pending write: the reconcile must refuse it instead of adopting.
	delete(f.instances.Data, dns)
	f.registrationAliases = []string{dns}
	tampered, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	tampered.Annotations[lifecycleTeardown] = "other:attempt"
	_, err = client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, tampered, metav1.UpdateOptions{})
	require.NoError(t, err)

	f.mutated = true
	err = f.cleanup(ctx)
	require.ErrorContains(t, err, "refusing to adopt")
}

func TestTrackResumedAlias(t *testing.T) {
	t.Parallel()
	f, _, dns := dnsLifecycleFixture(t)

	// The resumed dual state carries an alias this attempt never registered:
	// tracking it lets the cleanup withdraw it, and the tracking is idempotent.
	require.Empty(t, f.registrationAliases)
	f.trackResumedAlias(dns)
	require.Equal(t, []string{dns}, f.registrationAliases)
	f.trackResumedAlias(dns)
	require.Len(t, f.registrationAliases, 1)
}

func TestRegisterKeyRecordsInitialUIDOnDeconfiguredHandoff(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.checkHost = func(context.Context, string) (string, error) { return "BYOH_OK", nil }

	// A deconfigured same-job handoff carries no inherited identity: the
	// constructor leaves initialUID empty. The pool-address registration the
	// spec re-establishes must record the converged Node as the baseline the
	// alias churn replaces, or the duplicate-churn wait silently accepts the
	// first bootstrap and skips the churn proof.
	// Model the deconfigured retry-handoff shape the constructor would have
	// produced: registration gone, no Node, no teardown proof, no identity.
	mirrorDeconfiguredHandoff(t, f, client)
	f.initialUID = ""
	f.retryAdoption = true
	f.hostTeardownProven = true
	require.NoError(t, f.prepareForRegistration(ctx))

	// WMCO bootstraps the Node only after the registration write lands: the
	// guard's Node lookup must see nothing, and the fresh Node appears for the
	// convergence poll that follows the write.
	registrationWritten := false
	freshAdded := false
	client.PrependReactor("update", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		registrationWritten = true
		return false, nil, nil
	})
	client.PrependReactor("list", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		if registrationWritten && !freshAdded {
			freshAdded = true
			fresh := registrationNodeFixture(f.address, "supplied-node", "pool-fresh-1")
			if err := client.Tracker().Add(fresh); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})
	require.NoError(t, f.register(ctx))
	require.Equal(t, f.node.UID, f.initialUID,
		"a registration converging without an inherited identity must record the baseline UID for the churn wait")
}

func TestConstructorRecordsAdoptedDualState(t *testing.T) {
	jobID := "11111111-2222-4333-8444-555555555555"
	t.Setenv("JOB_SPEC", `{"prowjobid":"`+jobID+`"}`)
	_, client := lifecycleFixture(t)
	ctx := context.Background()
	dns := "ip-192-0-2-3.example.test"

	// The resumable duplicate-registration window: the reserved host registered
	// under both keys with this job's teardown marker, and the alias recorded on
	// the pool. suppliedHost admits this shape for any lifecycle of the job.
	previous := jobID + ":previous-attempt"
	instances, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	instances.Data[dns] = "username=" + instances.Data["192.0.2.3"][len("username="):]
	instances.Annotations[lifecycleOwner] = previous
	instances.Annotations[lifecycleTeardown] = previous
	_, err = client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	pool, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	pool.Annotations[lifecycleOwner] = previous
	pool.Annotations[lifecycleDNSAlias] = dns
	pool.Data["192.0.2.3"] = strings.Replace(pool.Data["192.0.2.3"], "test-id: ", "test-id: "+previous, 1)
	_, err = client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, pool, metav1.UpdateOptions{})
	require.NoError(t, err)

	f, err := newSuppliedBYOHLifecycle(ctx, client.CoreV1())
	require.NoError(t, err, "the constructor must adopt the resumable dual state")
	require.True(t, f.duplicateRegistration,
		"any lifecycle adopting the dual state must unwind it with the duplicate semantics")
	require.Contains(t, f.registrationAliases, dns,
		"the adopted alias must be tracked so every cleanup can withdraw it")
}

func TestPrepareForRegistrationUnwindsAdoptedDualState(t *testing.T) {
	t.Parallel()
	f, client, dns := dualFixture(t)
	ctx := context.Background()
	f.checkHost = func(context.Context, string) (string, error) { return "BYOH_OK", nil }
	// The constructor records the adopted alias (pinned by
	// TestConstructorRecordsAdoptedDualState); this test builds the struct
	// directly, so the recording is simulated here.
	f.registrationAliases = []string{dns}

	// An ordinary spec adopting the dual state must fully unwind it before it
	// can register the host: the pool key goes silently first, the alias fully
	// after, and the Node-removal wait converges only once both keys are gone.
	// WMCO removes the Node only when the LAST registration key is withdrawn,
	// so the Node stays present through the pool-key withdrawal and disappears
	// with the alias: the reactor removes it when the alias key leaves the
	// instances ConfigMap, exercising the real wait instead of pre-deleting it.
	nodeRemoved := false
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances {
			return false, nil, nil
		}
		if _, aliasGone := cm.Data[dns]; !aliasGone {
			return false, nil, nil
		}
		if nodeRemoved {
			return false, nil, nil
		}
		nodeRemoved = true
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", f.node.Name); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return false, nil, nil
	})

	require.NoError(t, f.prepareForRegistration(ctx))
	require.True(t, nodeRemoved, "the Node must survive the pool-key withdrawal and disappear only with the alias")
	current, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Data[f.address], "the pool-address registration must be withdrawn")
	require.Empty(t, current.Data[dns], "the alias registration must be withdrawn")
	require.Empty(t, f.registrationAliases, "the alias must leave the cleanup tracking once its removal is proven")
}

func TestReleaseResumesAfterCommittedPoolRelease(t *testing.T) {
	t.Parallel()
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// The pool release committed but its response was lost: the live pool is in
	// the released shape while the cached snapshot still carries the owner and
	// teardown markers. A repeated release pass must accept the exact released
	// shape and finish instead of refusing forever.
	mirrorDeconfiguredHandoff(t, f, client)
	livePool, err := client.CoreV1().ConfigMaps(wmcoNamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	livePool.Annotations[lifecycleOwner] = f.owner
	livePool.Annotations[lifecycleTeardown] = f.owner
	claimed, err := client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, livePool, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.pool = claimed
	f.claimed = true

	// Simulate the lost response: the live pool is already released while the
	// cache still holds the claimed shape.
	released := claimed.DeepCopy()
	delete(released.Annotations, lifecycleOwner)
	delete(released.Annotations, lifecycleTeardown)
	_, err = client.CoreV1().ConfigMaps(wmcoNamespace).Update(ctx, released, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, f.releaseOwnership(ctx), "the repeated release pass must accept this attempt's own committed pool release")
	require.False(t, f.claimed, "the confirmed release must discharge the claim")
}
