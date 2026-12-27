package byoh

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

func lifecycleFixture(t *testing.T) (*suppliedBYOHLifecycle, *fake.Clientset) {
	return lifecycleFixtureWithAddressType(t, "ip")
}

func lifecycleFixtureWithAddressType(t *testing.T, addressType string) (*suppliedBYOHLifecycle, *fake.Clientset) {
	t.Helper()
	addresses := []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}
	nodeAddressType := corev1.NodeInternalIP
	if addressType == "dns" {
		addresses = []string{"host1.example.test", "host2.example.test", "host3.example.test"}
		nodeAddressType = corev1.NodeInternalDNS
	}
	pool := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: suppliedPool, Namespace: winc.WMCONamespace, UID: "pool", ResourceVersion: "1", Annotations: map[string]string{"unrelated": "keep"}}, Data: map[string]string{}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: suppliedInstances, Namespace: winc.WMCONamespace, UID: "instances", ResourceVersion: "1", Labels: map[string]string{"unrelated": "keep"}, Annotations: map[string]string{"unrelated": "keep"}}, Data: map[string]string{}}
	for i, address := range addresses {
		disposable := "false"
		if i == 2 {
			disposable = "true"
		}
		pool.Data[address] = "status: available\nusername: Administrator\naddress-type: " + addressType + "\nplatform: none\ntest-id: \nallocated-at: \nlast-updated: 2026-11-01T00:00:00Z\ndisposable: " + disposable + "\n"
		cm.Data[address] = "username=Administrator"
	}
	address, user, selectedType, err := suppliedHost(pool, cm, "jobid")
	if err != nil {
		t.Fatal(err)
	}
	pool.Annotations[lifecycleOwner] = "run:attempt"
	pool.Data[address] = strings.Replace(pool.Data[address], "status: available", "status: allocated", 1)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "supplied-node", UID: "initial", Labels: map[string]string{"kubernetes.io/os": "windows", byohLabel: "true"}, Annotations: map[string]string{wmcoVersion: "test-version"}}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: nodeAddressType, Address: address}}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	client := fake.NewSimpleClientset(pool, cm, node)
	f := &suppliedBYOHLifecycle{core: client.CoreV1(), pool: pool.DeepCopy(), instances: cm.DeepCopy(), owner: "run:attempt", address: address, username: user, addressType: selectedType, node: node.DeepCopy(), initialUID: node.UID, checkHost: func(context.Context, string) (string, error) { return "BYOH_OK", nil }}
	return f, client
}

func TestSuppliedBYOHInventory(t *testing.T) {
	for _, mode := range []string{"valid", "missing", "duplicate", "owned", "alias", "extra-registration", "user", "disposable", "timestamp", "owner"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := lifecycleFixture(t)
			pool, cm := f.pool, f.instances
			pool.Annotations = nil
			pool.Data[f.address] = strings.Replace(pool.Data[f.address], "status: allocated", "status: available", 1)
			switch mode {
			case "missing":
				pool.Data[f.address] = strings.Replace(pool.Data[f.address], "username: Administrator\n", "", 1)
			case "duplicate":
				pool.Data[f.address] += "status: available\n"
			case "owned":
				pool.Data[f.address] = strings.Replace(pool.Data[f.address], "test-id: ", "test-id: foreign", 1)
			case "alias":
				pool.Data["host.example.test"] = pool.Data[f.address]
				delete(pool.Data, f.address)
			case "extra-registration":
				cm.Data["other.example.test"] = "username=other"
			case "user":
				cm.Data[f.address] = "username=other"
			case "disposable":
				pool.Data[f.address] = strings.Replace(pool.Data[f.address], "disposable: true", "disposable: false", 1)
			case "timestamp":
				pool.Data[f.address] = strings.Replace(pool.Data[f.address], "2026-11-01T00:00:00Z", "yesterday", 1)
			case "owner":
				cm.Annotations[lifecycleOwner] = "foreign"
			}
			address, _, _, err := suppliedHost(pool, cm, "jobid")
			if (err == nil) != (mode == "valid") {
				t.Fatalf("%s: %v", mode, err)
			}
			if mode == "valid" && address != "192.0.2.3" {
				t.Fatalf("selected %s; want the disposable host 192.0.2.3", address)
			}
		})
	}
}

func TestSuppliedBYOHInventoryDNS(t *testing.T) {
	f, _ := lifecycleFixtureWithAddressType(t, "dns")
	if f.addressType != "dns" || f.address != "host3.example.test" {
		t.Fatalf("selected addressType=%s address=%s; want dns host3.example.test", f.addressType, f.address)
	}
	node, err := f.selectedNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if node == nil || node.Name != f.node.Name {
		t.Fatal("DNS address did not resolve to the supplied Node")
	}
}

func TestSuppliedBYOHAllocatedOwnershipContract(t *testing.T) {
	f, _ := lifecycleFixture(t)
	f.jobID = "11111111-2222-3333-4444-555555555555"
	f.pool.Data[f.address] = strings.Replace(f.pool.Data[f.address], "test-id: ", "test-id: "+f.jobID+":previous", 1)
	require.NoError(t, f.validateAllocatedOwnership())

	f.pool.Data[f.address] = strings.Replace(f.pool.Data[f.address], f.jobID+":previous", "foreign-owner", 1)
	err := f.validateAllocatedOwnership()
	require.Error(t, err)
	if !strings.Contains(err.Error(), "owned by another lifecycle job") {
		t.Fatalf("unexpected ownership error: %v", err)
	}

	f.pool.Data[f.address] = strings.Replace(f.pool.Data[f.address], "status: allocated", "status: available", 1)
	require.NoError(t, f.validateAllocatedOwnership())
}

func TestSuppliedBYOHRetryAdoptionRegistersWithoutInitialDeconfigure(t *testing.T) {
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	delete(cm.Data, f.address)
	updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", f.node.Name))
	template := f.node.DeepCopy()
	f.node = nil
	f.initialUID = ""
	f.retryAdoption = true

	var checks []string
	f.checkHost = func(_ context.Context, command string) (string, error) {
		checks = append(checks, command)
		if f.node == nil {
			t.Fatal("configured-state check ran before the retry host was registered")
		}
		return "BYOH_OK", nil
	}
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		updated := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if updated.Name != suppliedInstances || updated.Data[f.address] == "" {
			return false, nil, nil
		}
		node := template.DeepCopy()
		node.UID = "new-node"
		if err := client.Tracker().Create(corev1.SchemeGroupVersion.WithResource("nodes"), node, ""); err != nil {
			t.Fatal(err)
		}
		return false, nil, nil
	})

	require.NoError(t, f.prepareForRegistration(ctx))
	if !f.mutated {
		t.Fatal("retry adoption did not retain cleanup ownership")
	}
	require.NoError(t, f.register(ctx))
	if f.node == nil || f.node.UID != "new-node" {
		t.Fatalf("retry host did not register with a new Node; got %#v", f.node)
	}
	if len(checks) != 1 || checks[0] != lifecycleConfiguredCommand {
		t.Fatalf("unexpected configured-state checks: %v", checks)
	}
}

func TestSuppliedBYOHProvisionerAnnotations(t *testing.T) {
	f, _ := lifecycleFixture(t)
	f.pool.Annotations = map[string]string{"windowsmachineconfig.openshift.io/byoh-pool": "provisioner"}
	f.instances.Annotations = map[string]string{"windowsmachineconfig.openshift.io/byoh-registration": "provisioner"}
	f.pool.Data[f.address] = strings.Replace(f.pool.Data[f.address], "status: allocated", "status: available", 1)
	if _, _, _, err := suppliedHost(f.pool, f.instances, "jobid"); err != nil {
		t.Fatalf("provisioner annotations must not block adoption: %v", err)
	}
	f.pool.Annotations[lifecycleOwner] = "foreign"
	if _, _, _, err := suppliedHost(f.pool, f.instances, "jobid"); err == nil {
		t.Fatal("active lifecycle ownership must block adoption")
	}
}

func TestSuppliedBYOHRegistrationGuards(t *testing.T) {
	for _, mode := range []string{"success", "lost-response", "lost-readback", "pool-replaced", "claim-lost", "registry-replaced", "new-alias", "changed-user", "foreign-owner", "conflict", "node-replaced", "foreign-workload", "ip-changed", "pending-workload"} {
		t.Run(mode, func(t *testing.T) {
			f, client := lifecycleFixture(t)
			ctx := context.Background()
			cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
			require.NoError(t, err)
			pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
			require.NoError(t, err)
			switch mode {
			case "pool-replaced":
				pool.UID = "replacement"
			case "claim-lost":
				pool.Data[f.address] = "status: available"
			case "registry-replaced":
				cm.UID = "replacement"
			case "new-alias":
				cm.Data["alias.example.test"] = "username=Administrator"
			case "changed-user":
				cm.Data[f.address] = "username=foreign"
			case "foreign-owner":
				cm.Annotations[lifecycleOwner] = "foreign"
			case "node-replaced":
				node := f.node.DeepCopy()
				node.UID = "replacement"
				_, err = f.core.Nodes().Update(ctx, node, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "foreign-workload":
				_, err = f.core.Pods("other").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload"}, Spec: corev1.PodSpec{NodeName: f.node.Name}}, metav1.CreateOptions{})
				require.NoError(t, err)
			case "ip-changed":
				node := f.node.DeepCopy()
				node.Status.Addresses[0].Address = "192.0.2.99"
				_, err = f.core.Nodes().Update(ctx, node, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "pending-workload":
				_, err = f.core.Pods("other").Create(ctx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "pending"},
					// Threat pods carry the os=Windows toleration; without it the
					// guard now (correctly) ignores them as unrelated churn.
					Spec: corev1.PodSpec{Tolerations: []corev1.Toleration{{Key: "os", Value: "Windows", Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoSchedule}}},
				}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			_, err = f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, cm, metav1.UpdateOptions{})
			require.NoError(t, err)
			_, err = f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, pool, metav1.UpdateOptions{})
			require.NoError(t, err)
			writes, failRead := 0, false
			client.PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
				if mode == "lost-readback" && failRead {
					failRead = false
					return true, nil, errors.New("readback lost")
				}
				return false, nil, nil
			})
			client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
				writes++
				if mode == "conflict" {
					return true, nil, errors.New("conflict")
				}
				if mode == "lost-response" || mode == "lost-readback" {
					wanted := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
					if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), wanted, winc.WMCONamespace); err != nil {
						t.Fatal(err)
					}
					failRead = true
					return true, nil, errors.New("response lost")
				}
				return false, nil, nil
			})
			err = f.setRegistration(ctx, false)
			success := mode == "success" || mode == "lost-response" || mode == "lost-readback"
			if (err == nil) != success {
				t.Fatalf("%s: %v", mode, err)
			}
			wantWrites := 0
			if success || mode == "conflict" {
				wantWrites = 1
			}
			if writes != wantWrites {
				t.Fatalf("unexpected mutation: %d", writes)
			}
			actual, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
			require.NoError(t, err)
			if actual.UID != cm.UID || !maps.Equal(actual.Labels, cm.Labels) || actual.Annotations["unrelated"] != "keep" || actual.Data["192.0.2.2"] != cm.Data["192.0.2.2"] {
				t.Fatal("unrelated state changed")
			}
			if mode == "lost-readback" && !maps.Equal(f.instances.Data, actual.Data) {
				// The committed mutation must be confirmed by the readback retry and
				// end up in the cache as the new confirmed state.
				t.Fatal("retry-confirmed state must match the live configuration")
			}
		})
	}
}

func TestSuppliedBYOHCompleteLifecycle(t *testing.T) {
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	originalPool := f.pool.DeepCopy()
	template := f.node.DeepCopy()
	var checks []string
	f.checkHost = func(_ context.Context, command string) (string, error) {
		checks = append(checks, command)
		return "BYOH_OK", nil
	}
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances {
			return false, nil, nil
		}
		if cm.Data[f.address] == "" {
			if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", template.Name); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		} else {
			node := template.DeepCopy()
			node.UID = "new-node"
			if err := client.Tracker().Create(corev1.SchemeGroupVersion.WithResource("nodes"), node, ""); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})
	for _, stage := range []func(context.Context) error{f.prepareForRegistration, f.register, f.cleanup} {
		if err := stage(ctx); err != nil {
			t.Fatal(err)
		}
	}
	cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	if cm.UID != "instances" || len(cm.Data) != 2 || cm.Data[f.address] != "" || !maps.Equal(pool.Data, originalPool.Data) {
		t.Fatal("unrelated registrations or reservation changed")
	}
	configured := 0
	for _, check := range checks {
		if check == lifecycleConfiguredCommand {
			configured++
		}
		if strings.Contains(check, "RESET") {
			t.Fatal("reset HostProcess command was issued during teardown")
		}
	}
	if configured != 3 {
		t.Fatalf("unexpected HostProcess check count: configured=%d", configured)
	}
	if f.mutated || pool.Annotations[lifecycleOwner] != "" || cm.Annotations[lifecycleOwner] != "" {
		t.Fatal("successful cleanup did not release the retry claim")
	}
	if pool.Annotations["unrelated"] != "keep" || cm.Annotations["unrelated"] != "keep" {
		t.Fatal("ownership release changed unrelated annotations")
	}
	if pool.Data[f.address] != originalPool.Data[f.address] {
		t.Fatal("ownership release changed the Terraform-owned allocation record")
	}
}

func TestSuppliedBYOHCleanupResumesAfterDeconfiguration(t *testing.T) {
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	f.mutated = true
	f.cleanupDeconfigured = true
	f.node = nil

	instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	delete(instances.Data, f.address)
	instances.Annotations[lifecycleOwner] = f.owner
	updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	poolUpdateFailed := false
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap).Name != suppliedPool || poolUpdateFailed {
			return false, nil, nil
		}
		poolUpdateFailed = true
		return true, nil, errors.New("transient pool update failure")
	})

	require.Error(t, f.cleanup(ctx))
	if !f.cleanupDeconfigured {
		t.Fatal("successful deconfiguration was not retained for cleanup retry")
	}
	require.NoError(t, f.cleanup(ctx))

	currentInstances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	currentPool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	if currentInstances.Annotations[lifecycleOwner] != "" || currentPool.Annotations[lifecycleOwner] != "" {
		t.Fatal("cleanup retry did not release ownership")
	}
	if f.mutated {
		t.Fatal("cleanup retry did not clear the mutation state")
	}
}

func TestSuppliedBYOHCleanupRetainsOwnershipWhenNodeDoesNotDisappear(t *testing.T) {
	f, _ := lifecycleFixture(t)
	f.mutated = true
	f.checkHost = func(_ context.Context, command string) (string, error) {
		if command != lifecycleConfiguredCommand {
			t.Fatalf("unexpected HostProcess command: %q", command)
		}
		return "BYOH_OK", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.cleanup(ctx); err == nil {
		t.Fatal("cleanup unexpectedly succeeded while the Node remained")
	}
	instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(context.Background(), suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(context.Background(), suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	if instances.Annotations[lifecycleOwner] != f.owner || pool.Annotations[lifecycleOwner] != f.owner {
		t.Fatal("ownership was released before Node disappearance was confirmed")
	}
}

func TestSuppliedBYOHDeconfigureDoesNotIssueResetHostProcessCommand(t *testing.T) {
	f, _ := lifecycleFixture(t)
	f.checkHost = func(_ context.Context, command string) (string, error) {
		if strings.Contains(command, "RESET") {
			t.Fatalf("reset HostProcess command was issued: %q", command)
		}
		return "BYOH_OK", nil
	}
	if err := f.setRegistration(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

func TestSuppliedBYOHCleanupContract(t *testing.T) {
	for _, mode := range []string{"success", "pool-replaced", "instances-owner-changed", "pool-owner-changed", "registration-restored"} {
		t.Run(mode, func(t *testing.T) {
			f, client := lifecycleFixture(t)
			ctx := context.Background()
			instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			delete(instances.Data, f.address)
			instances.Annotations[lifecycleOwner] = f.owner
			if _, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.instances = instances
			pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pool.Annotations[lifecycleOwner] = f.owner
			if _, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, pool, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "pool-replaced":
				replaced := pool.DeepCopy()
				replaced.UID = "replacement"
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), replaced, winc.WMCONamespace); err != nil {
					t.Fatal(err)
				}
			case "instances-owner-changed":
				changed := instances.DeepCopy()
				changed.Annotations[lifecycleOwner] = "foreign"
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), changed, winc.WMCONamespace); err != nil {
					t.Fatal(err)
				}
			case "pool-owner-changed":
				changed := pool.DeepCopy()
				changed.Annotations[lifecycleOwner] = "foreign"
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), changed, winc.WMCONamespace); err != nil {
					t.Fatal(err)
				}
			case "registration-restored":
				restored := instances.DeepCopy()
				restored.Data[f.address] = "username=" + f.username
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), restored, winc.WMCONamespace); err != nil {
					t.Fatal(err)
				}
			}
			err = f.releaseOwnership(ctx)
			if (err == nil) != (mode == "success") {
				t.Fatalf("%s: %v", mode, err)
			}
			if mode != "success" {
				return
			}
			currentInstances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			currentPool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if currentInstances.Annotations[lifecycleOwner] != "" || currentPool.Annotations[lifecycleOwner] != "" {
				t.Fatal("ownership annotations were not released")
			}
			if !maps.Equal(currentInstances.Data, instances.Data) || !maps.Equal(currentPool.Data, pool.Data) {
				t.Fatal("ownership release changed ConfigMap data")
			}
			if currentInstances.Data[f.address] != "" {
				t.Fatal("deconfigured registration was recreated")
			}
			if currentPool.Data[f.address] == "" {
				t.Fatal("Terraform-owned allocation record was removed")
			}
			if currentInstances.Annotations["unrelated"] != "keep" || currentPool.Annotations["unrelated"] != "keep" {
				t.Fatal("ownership release changed unrelated annotations")
			}
		})
	}
}

func TestSuppliedBYOHDeconfigureResumesAfterRegistrationRemoved(t *testing.T) {
	f, client := lifecycleFixture(t)
	ctx := context.Background()

	// Simulate an earlier attempt that removed the registration and then failed while
	// waiting for WMCO to delete the Node. The host is already deconfigured at this point.
	instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	delete(instances.Data, f.address)
	instances.Annotations[lifecycleOwner] = f.owner
	updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	f.checkHost = func(context.Context, string) (string, error) {
		t.Fatal("configured-state probe must not run after the registration is removed")
		return "", nil
	}
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))

	require.NoError(t, f.deconfigure(ctx))
	if f.node != nil {
		t.Fatal("deconfigure did not observe Node removal")
	}
}

func TestSuppliedBYOHDeconfigureRequiresConfiguredHostBeforeRemoval(t *testing.T) {
	f, _ := lifecycleFixture(t)
	f.checkHost = func(context.Context, string) (string, error) {
		return "", errors.New("services stopped")
	}

	require.Error(t, f.deconfigure(context.Background()))
	cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(context.Background(), suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	if cm.Data[f.address] == "" {
		t.Fatal("registration removed before the host was confirmed configured")
	}
}

func TestSuppliedBYOHRegistrationPresent(t *testing.T) {
	f, _ := lifecycleFixture(t)
	ctx := context.Background()

	present, err := f.registrationPresent(ctx)
	require.NoError(t, err)
	if !present {
		t.Fatal("registered host was reported as absent")
	}

	instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	delete(instances.Data, f.address)
	instances.Annotations[lifecycleOwner] = f.owner
	updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	present, err = f.registrationPresent(ctx)
	require.NoError(t, err)
	if present {
		t.Fatal("withdrawn registration was reported as present")
	}

	updated.Annotations[lifecycleOwner] = "foreign"
	if _, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.registrationPresent(ctx); err == nil {
		t.Fatal("foreign ownership was not rejected")
	}
}

func TestBYOHLifecycleOptIn(t *testing.T) {
	for _, test := range []struct {
		name, suite string
		wantRun     bool
	}{
		{name: "dedicated suite", suite: "windows-machine-config-operator/byoh-pool", wantRun: true},
		{name: "ordinary suite", suite: "windows-machine-config-operator/all"},
		{name: "missing suite"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if run := byohLifecycleOptIn(test.suite); run != test.wantRun {
				t.Fatalf("run=%t, want %t", run, test.wantRun)
			}
		})
	}
}

func TestSuppliedBYOHAdoptionAcceptsSameJobOwnership(t *testing.T) {
	f, _ := lifecycleFixture(t)
	// A previous attempt of this job retained its reservation: both ConfigMaps still
	// carry that attempt's owner annotation.
	f.pool.Annotations[lifecycleOwner] = "jobid:earlier-attempt"
	f.instances.Annotations[lifecycleOwner] = "jobid:earlier-attempt"
	address, _, _, err := suppliedHost(f.pool, f.instances, "jobid")
	if err != nil {
		t.Fatalf("same-job ownership must be adoptable: %v", err)
	}
	if address != f.address {
		t.Fatalf("adopted %q, want the disposable host %q", address, f.address)
	}
	f.pool.Annotations[lifecycleOwner] = "11111111-2222-4333-8444-555555555555:other"
	if _, _, _, err := suppliedHost(f.pool, f.instances, "jobid"); err == nil {
		t.Fatal("ownership from another job must block adoption")
	}
}

func unscheduledProbePod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test"},
		// The pod carries the os=Windows toleration, so it could actually land on
		// the selected host: without the toleration the guard rightly ignores it
		// as unrelated churn.
		Spec:   corev1.PodSpec{Tolerations: []corev1.Toleration{{Key: "os", Value: "Windows", Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoSchedule}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
}

func TestSuppliedBYOHNoWorkloadsWaitsForTransientChurn(t *testing.T) {
	f, client := lifecycleFixture(t)
	f.noWorkloadsPollInterval = 5 * time.Millisecond
	f.noWorkloadsPollTimeout = 3 * time.Second
	require.NoError(t, client.Tracker().Add(unscheduledProbePod("churn-pod")))
	lists := 0
	client.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		lists++
		if lists >= 2 {
			// The pending control plane replacement lands on a node after the first
			// observation: the churn passes and the guard must let it.
			require.NoError(t, client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), "test", "churn-pod"))
		}
		return false, nil, nil
	})
	require.NoError(t, f.noWorkloads(context.Background()))
	if lists < 2 {
		t.Fatalf("guard gave up after %d listings; it must wait for churn to clear", lists)
	}
}

func TestSuppliedBYOHNoWorkloadsStillBlocksPersistentWorkload(t *testing.T) {
	f, client := lifecycleFixture(t)
	f.noWorkloadsPollInterval = 5 * time.Millisecond
	f.noWorkloadsPollTimeout = 100 * time.Millisecond
	require.NoError(t, client.Tracker().Add(unscheduledProbePod("stuck-pod")))
	err := f.noWorkloads(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unscheduled workload test/stuck-pod might target the selected host")
}

func TestSuppliedBYOHNoWorkloadsIgnoresPodsThatCannotTolerateTheWindowsTaint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tols    []corev1.Toleration
		wantErr bool
	}{{
		name: "control plane replacement without the os toleration is unrelated churn",
	}, {
		name:    "empty-key Exists tolerates everything, so it is a threat",
		tols:    []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		wantErr: true,
	}, {
		name:    "os=Windows:NoSchedule toleration is a threat",
		tols:    []corev1.Toleration{{Key: "os", Value: "Windows", Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoSchedule}},
		wantErr: true,
	}, {
		name:    "os=Windows without effect covers NoSchedule, a threat",
		tols:    []corev1.Toleration{{Key: "os", Value: "Windows", Operator: corev1.TolerationOpEqual}},
		wantErr: true,
	}, {
		name:    "os=Windows:NoSchedule with the operator omitted defaults to Equal, a threat",
		tols:    []corev1.Toleration{{Key: "os", Value: "Windows", Effect: corev1.TaintEffectNoSchedule}},
		wantErr: true,
	}, {
		name: "master taints do not cover the Windows node taint",
		tols: []corev1.Toleration{{Key: "node-role.kubernetes.io/master", Operator: corev1.TolerationOpExists}},
	}, {
		name:    "os:Exists toleration admits any os taint value, a threat",
		tols:    []corev1.Toleration{{Key: "os", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		wantErr: true,
	}, {
		name:    "os:Exists without effect covers NoSchedule, a threat",
		tols:    []corev1.Toleration{{Key: "os", Operator: corev1.TolerationOpExists}},
		wantErr: true,
	}, {
		name: "empty-key Exists scoped to NoExecute never covers NoSchedule",
		tols: []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}},
	}, {
		name: "os=Windows scoped to NoExecute never covers NoSchedule",
		tols: []corev1.Toleration{{Key: "os", Value: "Windows", Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoExecute}},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f, client := lifecycleFixture(t)
			f.noWorkloadsPollInterval = time.Millisecond
			f.noWorkloadsPollTimeout = 50 * time.Millisecond
			require.NoError(t, client.Tracker().Add(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "churn", Namespace: "openshift-apiserver"},
				Spec:       corev1.PodSpec{Tolerations: tc.tols},
				Status:     corev1.PodStatus{Phase: corev1.PodPending},
			}))
			err := f.noWorkloads(context.Background())
			if tc.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), "might target the selected host")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestSuppliedBYOHAdoptionTransfersInstancesOwnership(t *testing.T) {
	jobID := "11111111-2222-4333-8444-555555555555"
	t.Setenv("JOB_SPEC", `{"prowjobid":"`+jobID+`"}`)
	_, client := lifecycleFixture(t)
	ctx := context.Background()

	// Model a retained reservation from a previous attempt of this job while the
	// host is still registered: both ConfigMaps carry that attempt's owner.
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

	f, err := newSuppliedBYOHLifecycle(ctx, client.CoreV1())
	require.NoError(t, err, "adoption of a same-job reservation must succeed")
	require.Equal(t, f.owner, f.instances.Annotations[lifecycleOwner],
		"the constructor must transfer the registration ownership to this attempt")
	require.Equal(t, f.owner, f.pool.Annotations[lifecycleOwner],
		"the pool claim must carry this attempt's owner")
	// The unit test proves the ownership handoff, not the HostProcess transport, so
	// the wire is stubbed exactly the way lifecycleFixture stubs it.
	f.checkHost = func(context.Context, string) (string, error) { return "BYOH_OK", nil }
	// WMCO removes the Node once the withdrawn registration is observed; the fake
	// client needs that removal for deconfigure's bounded wait to see it.
	require.NoError(t, client.CoreV1().Nodes().Delete(ctx, f.node.Name, metav1.DeleteOptions{}))

	// The handoff is only complete when the adopted lifecycle can actually withdraw
	// the registration the previous attempt left behind.
	require.NoError(t, f.deconfigure(ctx))
	after, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, after.Data[address], "deconfigure must withdraw the adopted registration")
	require.Equal(t, f.owner, after.Annotations[lifecycleOwner],
		"the transferred owner must survive the withdrawal")
}

func TestSuppliedBYOHCleanupRetainsReservationWhenVerificationFailed(t *testing.T) {
	f, _ := lifecycleFixture(t)
	ctx := context.Background()
	f.mutated = true
	f.cleanupDeconfigured = true
	// Mirror the deconfigured state: the registration is withdrawn and ownership is
	// in place; only the post-deconfiguration cleanup verification failed.
	instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	delete(instances.Data, f.address)
	instances.Annotations[lifecycleOwner] = f.owner
	updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.instances = updated

	f.retainReservation = true
	require.NoError(t, f.cleanup(ctx))

	// The reservation survives a verification failure: both ownership annotations
	// stay so Terraform teardown owns the unproven-clean host.
	currentInstances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, f.owner, currentInstances.Annotations[lifecycleOwner],
		"ownership must be retained when cleanup verification failed")
	currentPool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, f.owner, currentPool.Annotations[lifecycleOwner],
		"the pool claim must be retained when cleanup verification failed")

	// Clearing retention releases normally, so a verified host is never stranded.
	f.retainReservation = false
	require.NoError(t, f.cleanup(ctx))
	released, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, released.Annotations[lifecycleOwner],
		"clearing retention must release ownership normally")
}

func TestSuppliedBYOHAdoptionTransferConflictNamesFailingGuard(t *testing.T) {
	jobID := "11111111-2222-4333-8444-555555555555"
	t.Setenv("JOB_SPEC", `{"prowjobid":"`+jobID+`"}`)
	_, client := lifecycleFixture(t)
	ctx := context.Background()

	// A previous attempt of this job holds the reservation with its registration
	// still live, exactly like the successful-transfer test.
	pool, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	require.NoError(t, err)
	instances, err := client.CoreV1().ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	require.NoError(t, err)
	previous := jobID + ":earlier-attempt"
	pool.Annotations[lifecycleOwner] = previous
	instances.Annotations[lifecycleOwner] = previous
	pool.Data[fAddressFixture(t, pool)] = strings.Replace(pool.Data[fAddressFixture(t, pool)], "status: available", "status: allocated", 1)
	pool.Data[fAddressFixture(t, pool)] = strings.Replace(pool.Data[fAddressFixture(t, pool)], "test-id: ", "test-id: "+previous, 1)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, pool, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().ConfigMaps(winc.WMCONamespace).Update(ctx, instances, metav1.UpdateOptions{})
	require.NoError(t, err)

	// The instances update succeeds but a concurrent change rides along: the update
	// response carries different data, so the readback guard fails with a nil
	// update error. The constructor must name the failing guard, never wrap nil.
	client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		incoming := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if incoming.Name != suppliedInstances {
			return false, nil, nil
		}
		mutated := incoming.DeepCopy()
		mutated.Data["192.0.2.2"] = "username=meddler"
		if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), mutated, winc.WMCONamespace); err != nil {
			t.Fatal(err)
		}
		return true, mutated, nil
	})

	_, err = newSuppliedBYOHLifecycle(ctx, client.CoreV1())
	require.Error(t, err, "the conflicted transfer must fail the constructor")
	require.Contains(t, err.Error(), "instances ownership transfer conflicted")
	require.Contains(t, err.Error(), "dataEqual=false")
	require.NotContains(t, err.Error(), "%!w", "a nil update error must never be wrapped")
}

func fAddressFixture(t *testing.T, pool *corev1.ConfigMap) string {
	t.Helper()
	for address, record := range pool.Data {
		if strings.Contains(record, "disposable: true") {
			return address
		}
	}
	t.Fatal("no disposable host in the fixture pool")
	return ""
}
