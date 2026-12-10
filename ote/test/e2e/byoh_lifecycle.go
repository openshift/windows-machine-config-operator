package winc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	e2e "k8s.io/kubernetes/test/e2e/framework"
)

const (
	suppliedPool       = "windows-node-pool"
	suppliedInstances  = "windows-instances"
	lifecycleOwner     = "windowsmachineconfig.openshift.io/byoh-lifecycle-owner"
	byohLabel          = "windowsmachineconfig.openshift.io/byoh"
	wmcoVersion        = "windowsmachineconfig.openshift.io/version"
	wmcoDesiredVersion = "windowsmachineconfig.openshift.io/desired-version"
)

type suppliedBYOHLifecycle struct {
	core                     corev1client.CoreV1Interface
	pool, instances          *corev1.ConfigMap
	address, username, owner string
	addressType              string
	node                     *corev1.Node
	initialUID               types.UID
	jobID                    string
	// The unscheduled-workload guard only takes effect after it holds for the whole
	// bounded wait: fresh clusters routinely schedule control plane replacements while
	// the suite runs, and one instantaneous catch of such a wave must not strand the
	// host. Injected so unit tests can shrink the poll.
	noWorkloadsPollInterval time.Duration
	noWorkloadsPollTimeout  time.Duration
	checkHost               func(context.Context, string) (string, error)
	mutated                 bool
	retryAdoption           bool
	cleanupDeconfigured     bool
	// retainReservation keeps the pool allocation and both ownership annotations in
	// place when a deconfigured host failed its post-deconfiguration verification:
	// an unproven-clean host must never be handed to another attempt, so Terraform
	// owns its teardown instead of the pool.
	retainReservation bool
}

// Only the existing dedicated three-address handoff is supported. The explicitly
// disposable host is selected so reusable hosts remain untouched. The lifecycle-owner
// annotation carries jobID:attemptID like the pool record's test-id: a previous attempt
// of this same job may be adopted again -- a failed or interrupted cleanup retains its
// reservation, and punishing every later spec of the same job for it would strand the
// pool behind one transient failure. Ownership from a different job still blocks
// adoption.
func suppliedHost(pool, instances *corev1.ConfigMap, jobID string) (string, string, string, error) {
	if pool.UID == "" || instances.UID == "" || len(pool.Data) != 3 || (len(instances.Data) != 3 && len(instances.Data) != 2) {
		return "", "", "", fmt.Errorf("expected three supplied address records and two or three existing registrations with object UIDs")
	}
	if owner := pool.Annotations[lifecycleOwner]; owner != "" && !strings.HasPrefix(owner, jobID+":") {
		return "", "", "", fmt.Errorf("existing BYOH lifecycle ownership from another job prevents adoption of %s", pool.Name)
	}
	if owner := instances.Annotations[lifecycleOwner]; owner != "" && !strings.HasPrefix(owner, jobID+":") {
		return "", "", "", fmt.Errorf("existing BYOH lifecycle ownership from another job prevents adoption of %s", instances.Name)
	}
	addresses := slices.Sorted(maps.Keys(pool.Data))
	selected, username, selectedAddressType, disposable := "", "", "", 0
	for _, address := range addresses {
		fields := map[string]string{}
		for _, line := range strings.Split(pool.Data[address], "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			key, value, ok := strings.Cut(line, ":")
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			if !ok {
				return "", "", "", fmt.Errorf("invalid producer record for %s", address)
			}
			if _, duplicate := fields[key]; duplicate {
				return "", "", "", fmt.Errorf("duplicate producer field %s", key)
			}
			fields[key] = value
		}
		for _, key := range []string{"status", "username", "address-type", "platform", "test-id", "allocated-at", "last-updated", "disposable"} {
			if _, ok := fields[key]; !ok {
				return "", "", "", fmt.Errorf("producer record %s missing %s", address, key)
			}
		}
		if len(fields) != 8 || (fields["status"] != "available" && fields["status"] != "allocated") || (fields["address-type"] != "ip" && fields["address-type"] != "dns") || fields["platform"] == "" || fields["username"] == "" || len(strings.Fields(fields["username"])) != 1 {
			return "", "", "", fmt.Errorf("producer record %s is not an unowned available host", address)
		}
		if fields["address-type"] == "ip" {
			ip := net.ParseIP(address)
			if ip == nil || ip.To4() == nil || ip.String() != address {
				return "", "", "", fmt.Errorf("producer record %s requires a canonical IPv4 address", address)
			}
		} else if address == "" || len(strings.Fields(address)) != 1 {
			return "", "", "", fmt.Errorf("producer record %s requires a canonical DNS address", address)
		}
		if fields["status"] == "available" && (fields["test-id"] != "" || fields["allocated-at"] != "") {
			return "", "", "", fmt.Errorf("producer record %s is not an unowned available host", address)
		}
		if _, err := time.Parse(time.RFC3339, fields["last-updated"]); err != nil {
			return "", "", "", fmt.Errorf("invalid producer timestamp for %s", address)
		}
		if registration, exists := instances.Data[address]; exists {
			if registration != "username="+fields["username"] {
				return "", "", "", fmt.Errorf("registration does not match supplied username for %s", address)
			}
		} else if fields["disposable"] != "true" || fields["status"] != "allocated" {
			return "", "", "", fmt.Errorf("missing registration for non-retry host %s", address)
		}
		switch fields["disposable"] {
		case "true":
			disposable++
			if selected == "" {
				selected, username, selectedAddressType = address, fields["username"], fields["address-type"]
			}
		case "false":
		default:
			return "", "", "", fmt.Errorf("invalid disposable designation for %s", address)
		}
	}
	if disposable != 1 || len(instances.Data) < 2 || len(instances.Data) > 3 {
		return "", "", "", fmt.Errorf("expected two reusable hosts, one designated disposable host, and a valid retry registration set")
	}
	return selected, username, selectedAddressType, nil
}

func suppliedHostField(record, key string) (string, error) {
	for _, line := range strings.Split(record, "\n") {
		lineKey, value, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(lineKey) == key {
			return strings.TrimSpace(value), nil
		}
	}
	return "", fmt.Errorf("producer record is missing %s", key)
}

func (f *suppliedBYOHLifecycle) validateAllocatedOwnership() error {
	status, err := suppliedHostField(f.pool.Data[f.address], "status")
	if err != nil {
		return err
	}
	if status != "allocated" {
		return nil
	}
	testID, err := suppliedHostField(f.pool.Data[f.address], "test-id")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(testID, f.jobID+":") {
		return fmt.Errorf("selected allocated host is owned by another lifecycle job")
	}
	return nil
}

func newSuppliedBYOHLifecycle(ctx context.Context, core corev1client.CoreV1Interface) (*suppliedBYOHLifecycle, error) {
	var job struct {
		ID string `json:"prowjobid"`
	}
	if json.Unmarshal([]byte(os.Getenv("JOB_SPEC")), &job) != nil || !regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`).MatchString(job.ID) || job.ID == "00000000-0000-0000-0000-000000000000" {
		return nil, fmt.Errorf("dedicated lifecycle requires a valid JOB_SPEC.prowjobid")
	}
	f := &suppliedBYOHLifecycle{core: core, jobID: job.ID, owner: job.ID + ":" + string(uuid.NewUUID()),
		noWorkloadsPollInterval: 10 * time.Second, noWorkloadsPollTimeout: 5 * time.Minute}
	f.checkHost = f.checkHostProcess
	cm := core.ConfigMaps(wmcoNamespace)
	var err error
	if f.pool, err = cm.Get(ctx, suppliedPool, metav1.GetOptions{}); err != nil {
		return nil, err
	}
	if f.instances, err = cm.Get(ctx, suppliedInstances, metav1.GetOptions{}); err != nil {
		return nil, err
	}
	// A retained reservation from an earlier attempt of this job is adopted: the owner
	// annotation and the pool record then carry this attempt's identity.
	if f.address, f.username, f.addressType, err = suppliedHost(f.pool, f.instances, f.jobID); err != nil {
		return nil, err
	}
	if err = f.validateAllocatedOwnership(); err != nil {
		return nil, err
	}
	if f.node, err = f.selectedNode(ctx); err != nil {
		return nil, err
	}
	_, registered := f.instances.Data[f.address]
	f.retryAdoption = !registered && strings.Contains(f.pool.Data[f.address], "status: allocated")
	if f.node == nil && !f.retryAdoption {
		return nil, fmt.Errorf("selected supplied host is not a converged Ready BYOH Node")
	}
	if f.node != nil && !suppliedNodeReady(f.node) {
		return nil, fmt.Errorf("selected supplied host is not a converged Ready BYOH Node")
	}
	if f.node != nil {
		f.initialUID = f.node.UID
	}
	if err = f.noWorkloads(ctx); err != nil {
		return nil, err
	}
	reserved := f.pool.DeepCopy()
	if reserved.Annotations == nil {
		reserved.Annotations = map[string]string{}
	}
	reserved.Annotations[lifecycleOwner] = f.owner
	lines := strings.Split(reserved.Data[f.address], "\n")
	values := map[string]string{"status": "allocated", "test-id": f.owner, "allocated-at": time.Now().UTC().Format(time.RFC3339), "last-updated": time.Now().UTC().Format(time.RFC3339)}
	for i, line := range lines {
		key, _, _ := strings.Cut(line, ":")
		if value, ok := values[strings.TrimSpace(key)]; ok {
			lines[i] = strings.TrimSpace(key) + ": " + value
		}
	}
	reserved.Data[f.address] = strings.Join(lines, "\n")
	// One atomic claim. Retain it until cleanup proves the host is safe to retry.
	if f.pool, err = cm.Update(ctx, reserved, metav1.UpdateOptions{}); err != nil {
		return nil, fmt.Errorf("pool claim uncertain or conflicted; no host changes attempted: %w", err)
	}
	// Complete the ownership handoff for an adopted reservation: suppliedHost admits
	// only a previous attempt of this job, but the instances ConfigMap still carries
	// that attempt's owner, and registrationConfigMap rejects any owner that is not
	// this attempt's. Transfer the annotation with the same identity and readback
	// guards the pool claim uses; a foreign owner never reaches this point.
	if previous := f.instances.Annotations[lifecycleOwner]; previous != "" && previous != f.owner {
		claimed := f.instances.DeepCopy()
		claimed.Annotations[lifecycleOwner] = f.owner
		updated, err := cm.Update(ctx, claimed, metav1.UpdateOptions{})
		if err != nil {
			return nil, fmt.Errorf("instances ownership transfer uncertain; no host changes attempted: %w", err)
		}
		if updated.UID != f.instances.UID || updated.Annotations[lifecycleOwner] != f.owner || !maps.Equal(updated.Data, f.instances.Data) {
			// The update response was fine but the readback guard was not: name the
			// failing guard instead of wrapping the nil update error.
			return nil, fmt.Errorf("instances ownership transfer conflicted; no host changes attempted: UID=%s owner=%s dataEqual=%t", updated.UID, updated.Annotations[lifecycleOwner], maps.Equal(updated.Data, f.instances.Data))
		}
		f.instances = updated
		e2e.Logf("BYOH lifecycle: transferred registration ownership from previous attempt %s for host %s", previous, f.address)
	}
	if f.node != nil {
		e2e.Logf("BYOH lifecycle: reserved host %s, Node %s UID %s until job teardown", f.address, f.node.Name, f.initialUID)
	} else {
		e2e.Logf("BYOH lifecycle: adopted deconfigured retry host %s until job teardown", f.address)
	}
	return f, nil
}

func suppliedNodeReady(node *corev1.Node) bool {
	if _, upgrading := node.Labels["windowsmachineconfig.openshift.io/upgrading"]; upgrading {
		return false
	}
	if node.Labels[byohLabel] != "true" || node.DeletionTimestamp != nil || node.Spec.Unschedulable || node.Annotations[wmcoVersion] == "" {
		return false
	}
	if wanted := node.Annotations[wmcoDesiredVersion]; wanted != "" && wanted != node.Annotations[wmcoVersion] {
		return false
	}
	for key := range node.Annotations {
		if strings.Contains(key, "reboot") {
			return false
		}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (f *suppliedBYOHLifecycle) selectedNode(ctx context.Context) (*corev1.Node, error) {
	nodes, err := f.core.Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var found *corev1.Node
	for i := range nodes.Items {
		node := &nodes.Items[i]
		for _, address := range node.Status.Addresses {
			if address.Address != f.address {
				continue
			}
			if (f.addressType == "ip" && address.Type != corev1.NodeInternalIP) ||
				(f.addressType == "dns" && address.Type != corev1.NodeInternalDNS) {
				continue
			}
			if found != nil || node.UID == "" || node.Labels["kubernetes.io/os"] != "windows" || len(node.OwnerReferences) != 0 || node.Annotations["machine.openshift.io/machine"] != "" {
				return nil, fmt.Errorf("ambiguous or non-BYOH Node for selected address")
			}
			if node.Labels[byohLabel] != "true" && (f.instances.Annotations[lifecycleOwner] != f.owner || f.instances.Data[f.address] != "username="+f.username) {
				return nil, fmt.Errorf("selected Node is not BYOH and not being configured by this attempt")
			}
			found = node
		}
	}
	if f.node != nil {
		retained, err := f.core.Nodes().Get(ctx, f.node.Name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		if err == nil && (retained.UID != f.node.UID || found == nil) {
			return nil, fmt.Errorf("retained Node was replaced or its IP changed")
		}
	}
	if found != nil && f.node != nil && found.UID != f.node.UID {
		return nil, fmt.Errorf("selected Node UID changed unexpectedly")
	}
	return found, nil
}

func (f *suppliedBYOHLifecycle) noWorkloads(ctx context.Context) error {
	var last error
	err := wait.PollUntilContextTimeout(ctx, f.noWorkloadsPollInterval, f.noWorkloadsPollTimeout, true, func(ctx context.Context) (bool, error) {
		if err := f.noWorkloadsOnce(ctx); err != nil {
			last = err
			e2e.Logf("BYOH lifecycle: waiting for workloads to clear before touching host %s: %v", f.address, err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		if last != nil && errors.Is(err, context.DeadlineExceeded) {
			return last
		}
		return err
	}
	return nil
}

// noWorkloadsOnce is the instantaneous form of the workload guard: no unscheduled
// workload may be able to land on the selected host, and no workload may already run
// on it.
func (f *suppliedBYOHLifecycle) noWorkloadsOnce(ctx context.Context) error {
	pods, err := f.core.Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if pod.Spec.NodeName == "" && (pod.Spec.OS == nil || pod.Spec.OS.Name != corev1.Linux) && pod.Spec.NodeSelector["kubernetes.io/os"] != "linux" {
			if podToleratesWindowsTaint(pod.Spec.Tolerations) {
				return fmt.Errorf("unscheduled workload %s/%s might target the selected host", pod.Namespace, pod.Name)
			}
			// A pending pod without an os=Windows toleration can never land on the
			// selected host: the BYOH node taints os=Windows:NoSchedule. Control plane
			// replacements on fresh clusters (openshift-apiserver, oauth) pend for
			// 10+ minutes after install and are unrelated churn, not threats.
			e2e.Logf("BYOH lifecycle: ignoring unrelated unscheduled workload %s/%s: it cannot tolerate the Windows node taint", pod.Namespace, pod.Name)
		}
		if f.node != nil && pod.Spec.NodeName == f.node.Name {
			return fmt.Errorf("selected host has active workload %s/%s; refusing to drain it", pod.Namespace, pod.Name)
		}
	}
	return nil
}

// podToleratesWindowsTaint reports whether a pod could ever be scheduled onto a
// node with the os=Windows:NoSchedule taint. Matching the Kubernetes schedulers'
// toleration semantics: an empty-key Exists toleration admits everything but only
// when its effect is empty or NoSchedule; a keyed os Exists toleration admits any
// os taint value; an equal-form toleration matches the Windows value. A toleration
// scoped to a different effect (NoExecute, PreferNoSchedule) never covers
// NoSchedule.
func podToleratesWindowsTaint(tolerations []corev1.Toleration) bool {
	effectCoversNoSchedule := func(effect corev1.TaintEffect) bool {
		return effect == corev1.TaintEffectNoSchedule || effect == ""
	}
	for _, t := range tolerations {
		if t.Operator == corev1.TolerationOpExists && t.Key == "" && effectCoversNoSchedule(t.Effect) {
			return true
		}
		if t.Key == "os" && t.Operator == corev1.TolerationOpExists && effectCoversNoSchedule(t.Effect) {
			return true
		}
		// An omitted operator is the API's default for Equal: a toleration written
		// without an operator matches like the explicit form.
		if t.Key == "os" && t.Value == "Windows" && (t.Operator == corev1.TolerationOpEqual || t.Operator == "") && effectCoversNoSchedule(t.Effect) {
			return true
		}
	}
	return false
}

func (f *suppliedBYOHLifecycle) authority(ctx context.Context) error {
	pool, err := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if pool.UID != f.pool.UID || pool.Annotations[lifecycleOwner] != f.owner || pool.Data[f.address] != f.pool.Data[f.address] {
		return fmt.Errorf("selected host reservation changed; refusing mutation")
	}
	return nil
}

func (f *suppliedBYOHLifecycle) setRegistration(ctx context.Context, present bool) error {
	if err := f.authority(ctx); err != nil {
		return err
	}
	cm, err := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cm.UID != f.instances.UID || !maps.Equal(cm.Data, f.instances.Data) || cm.Annotations[lifecycleOwner] != f.instances.Annotations[lifecycleOwner] {
		return fmt.Errorf("registration set or ownership changed; refusing update")
	}
	if err := f.authority(ctx); err != nil {
		return err
	}
	node, err := f.selectedNode(ctx)
	if err != nil {
		return err
	}
	if present && node != nil {
		return fmt.Errorf("host is still registered as a Node")
	}
	if !present && f.node == nil {
		f.node = node
	}
	if err := f.noWorkloads(ctx); err != nil {
		return err
	}
	wanted := cm.DeepCopy()
	if wanted.Annotations == nil {
		wanted.Annotations = map[string]string{}
	}
	wanted.Annotations[lifecycleOwner] = f.owner
	if present {
		wanted.Data[f.address] = "username=" + f.username
	} else {
		delete(wanted.Data, f.address)
	}
	f.mutated = true
	f.instances = wanted
	_, updateErr := f.core.ConfigMaps(wmcoNamespace).Update(ctx, wanted, metav1.UpdateOptions{})
	// Read back even an error: a lost response is not proof that the update did not happen.
	current, readErr := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	if readErr == nil && current.UID == wanted.UID && maps.Equal(current.Data, wanted.Data) && current.Annotations[lifecycleOwner] == f.owner {
		f.instances = current
		return nil
	}
	return errors.Join(fmt.Errorf("registration update not confirmed; reservation retained"), updateErr, readErr)
}

func (f *suppliedBYOHLifecycle) reset(ctx context.Context) error {
	if f.node == nil || f.node.Name == "" || f.node.UID == "" {
		return fmt.Errorf("cannot wait for Node removal without the selected Node identity")
	}
	expectedName, expectedUID := f.node.Name, f.node.UID
	var last string
	// The withdrawal wait matches the registration wait's budget: fresh clusters roll
	// their control plane while the suite runs, and WMCO's Node deletion can lag
	// behind the host deconfiguration by more than ten minutes while the operator
	// itself rides out the same wave. The system still converges - a later spec on
	// the same pool observed the removal - so the wait must be able to see it.
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 20*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := f.authority(ctx); err != nil {
			return false, err
		}
		cm, err := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if cm.UID != f.instances.UID || !maps.Equal(cm.Data, f.instances.Data) || cm.Annotations[lifecycleOwner] != f.owner {
			return false, fmt.Errorf("registration changed during WMCO teardown")
		}
		node, err := f.core.Nodes().Get(ctx, expectedName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			f.node = nil
			e2e.Logf("BYOH lifecycle: WMCO deconfiguration removed Node %s UID %s for host %s", expectedName, expectedUID, f.address)
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if node.UID != expectedUID {
			return false, fmt.Errorf("Node %s was replaced while waiting for UID %s to disappear; got UID %s", expectedName, expectedUID, node.UID)
		}
		deletion := "none"
		if node.DeletionTimestamp != nil {
			deletion = node.DeletionTimestamp.UTC().Format(time.RFC3339)
		}
		ready := "unknown"
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady {
				ready = string(condition.Status)
				break
			}
		}
		last = fmt.Sprintf("Node=%s UID=%s deletionTimestamp=%s Ready=%s", node.Name, node.UID, deletion, ready)
		return false, nil
	})
	if err != nil {
		if last == "" {
			last = "no Node state observed"
		}
		return errors.Join(fmt.Errorf("WMCO did not remove Node %s UID %s for host %s: %w", expectedName, expectedUID, f.address, err), errors.New(last))
	}
	return nil
}

func (f *suppliedBYOHLifecycle) assertHostConfigured(ctx context.Context) error {
	if _, err := f.checkHost(ctx, lifecycleConfiguredCommand); err != nil {
		return fmt.Errorf("host configured-state check failed: %w", err)
	}
	return nil
}

func (f *suppliedBYOHLifecycle) prepareForRegistration(ctx context.Context) error {
	if !f.retryAdoption {
		return f.deconfigure(ctx)
	}
	if f.node != nil {
		return fmt.Errorf("retry host still has Node %s", f.node.Name)
	}
	if _, registered := f.instances.Data[f.address]; registered {
		return fmt.Errorf("retry host %s is still registered", f.address)
	}
	if !strings.Contains(f.pool.Data[f.address], "status: allocated") {
		return fmt.Errorf("retry host %s is not allocated", f.address)
	}
	f.mutated = true
	return nil
}

// registrationConfigMap returns the live windows-instances ConfigMap after validating that
// it is still the object this lifecycle owns.
func (f *suppliedBYOHLifecycle) registrationConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	if err := f.authority(ctx); err != nil {
		return nil, err
	}
	cm, err := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if cm.UID != f.instances.UID {
		return nil, fmt.Errorf("registration owner changed; refusing update")
	}
	if owner := cm.Annotations[lifecycleOwner]; owner != "" && owner != f.owner {
		return nil, fmt.Errorf("registration ownership changed; refusing update")
	}
	return cm, nil
}

// registrationPresent reports whether the supplied host is still registered. It is used to
// distinguish a deconfiguration failure before withdrawal from one after withdrawal.
func (f *suppliedBYOHLifecycle) registrationPresent(ctx context.Context) (bool, error) {
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return false, err
	}
	return cm.Data[f.address] != "", nil
}

// deconfigure removes the registration and waits for WMCO to delete the Node. It is
// resumable: an earlier attempt may already have removed the registration, in which case
// the host is no longer required to be configured and only the Node-removal wait repeats.
func (f *suppliedBYOHLifecycle) deconfigure(ctx context.Context) error {
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	if _, registered := cm.Data[f.address]; registered {
		if err := f.assertHostConfigured(ctx); err != nil {
			return err
		}
		if err := f.setRegistration(ctx, false); err != nil {
			return err
		}
	} else {
		// Keep the cached registration equal to the live one so reset can detect changes.
		f.instances = cm
	}
	return f.reset(ctx)
}

func (f *suppliedBYOHLifecycle) register(ctx context.Context) error {
	if err := f.setRegistration(ctx, true); err != nil {
		return err
	}
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 20*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := f.authority(ctx); err != nil {
			return false, err
		}
		node, err := f.selectedNode(ctx)
		if err != nil || node == nil {
			return false, err
		}
		if node.UID == f.initialUID {
			return false, fmt.Errorf("old Node UID reused instead of a fresh registration")
		}
		f.node = node
		return suppliedNodeReady(node), nil
	})
	if err != nil {
		return fmt.Errorf("selected host did not become Ready: %w", err)
	}
	if _, err := f.checkHost(ctx, lifecycleConfiguredCommand); err != nil {
		return err
	}
	node, err := f.core.Nodes().Get(ctx, f.node.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("re-read selected Node after the configured-state probe: %w", err)
	}
	if node.UID != f.node.UID || !suppliedNodeReady(node) {
		return fmt.Errorf("selected Node changed or is no longer Ready after the configured-state probe")
	}
	f.node = node
	e2e.Logf("BYOH lifecycle: host %s is configured with new Ready Node UID %s", f.address, f.node.UID)
	return nil
}

func (f *suppliedBYOHLifecycle) cleanup(ctx context.Context) error {
	if !f.mutated {
		return nil
	}
	// Never recreate initial registrations or free an uncertain host. Terraform owns final destruction.
	if !f.cleanupDeconfigured {
		if err := f.deconfigure(ctx); err != nil {
			return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
		}
		f.cleanupDeconfigured = true
	}
	if f.retainReservation {
		// The deconfigured host failed its cleanup verification: keep the reservation
		// so no later attempt adopts an unproven-clean host. Terraform owns it now.
		e2e.Logf("BYOH lifecycle: retaining reservation of host %s for teardown; cleanup verification failed", f.address)
		return nil
	}
	if err := f.releaseOwnership(ctx); err != nil {
		return fmt.Errorf("cleanup ownership release failed; selected host remains allocated: %w", err)
	}
	f.mutated = false
	return nil
}

func (f *suppliedBYOHLifecycle) releaseOwnership(ctx context.Context) error {
	instances, err := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	if err != nil {
		return err
	}
	instanceOwner := instances.Annotations[lifecycleOwner]
	if instances.UID != f.instances.UID || (instanceOwner != f.owner && instanceOwner != "") ||
		!maps.Equal(instances.Data, f.instances.Data) || instances.Data[f.address] != "" {
		return fmt.Errorf("instances ownership or registration changed during cleanup; refusing release")
	}
	updatedInstances := instances
	if instanceOwner == f.owner {
		releasedInstances := instances.DeepCopy()
		delete(releasedInstances.Annotations, lifecycleOwner)
		if len(releasedInstances.Annotations) == 0 {
			releasedInstances.Annotations = nil
		}
		updatedInstances, err = f.core.ConfigMaps(wmcoNamespace).Update(ctx, releasedInstances, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		if updatedInstances.UID != instances.UID || !maps.Equal(updatedInstances.Data, instances.Data) || updatedInstances.Annotations[lifecycleOwner] != "" {
			return fmt.Errorf("instances ownership release not confirmed")
		}
	}
	f.instances = updatedInstances

	pool, err := f.core.ConfigMaps(wmcoNamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	poolOwner := pool.Annotations[lifecycleOwner]
	if pool.UID != f.pool.UID || (poolOwner != f.owner && poolOwner != "") || !maps.Equal(pool.Data, f.pool.Data) {
		return fmt.Errorf("pool ownership or allocation changed during cleanup; refusing release")
	}
	updatedPool := pool
	if poolOwner == f.owner {
		releasedPool := pool.DeepCopy()
		delete(releasedPool.Annotations, lifecycleOwner)
		if len(releasedPool.Annotations) == 0 {
			releasedPool.Annotations = nil
		}
		updatedPool, err = f.core.ConfigMaps(wmcoNamespace).Update(ctx, releasedPool, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		if updatedPool.UID != pool.UID || !maps.Equal(updatedPool.Data, pool.Data) || updatedPool.Annotations[lifecycleOwner] != "" {
			return fmt.Errorf("pool ownership release not confirmed")
		}
	}
	f.pool = updatedPool
	return nil
}
