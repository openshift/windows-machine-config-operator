package byoh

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

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

const (
	suppliedPool       = "windows-node-pool"
	suppliedInstances  = "windows-instances"
	lifecycleOwner     = "windowsmachineconfig.openshift.io/byoh-lifecycle-owner"
	lifecycleTeardown  = "windowsmachineconfig.openshift.io/byoh-lifecycle-teardown"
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
	// duplicateRegistration is wired by the OCP-42516 spec: the reserved host is
	// deliberately registered under its DNS alias while its pool-address
	// registration stays live, WMCO tears the first bootstrap down and converges
	// under the lexicographically last key, and the pool key is withdrawn without
	// a Node-removal wait while the alias still holds the host.
	duplicateRegistration bool
	// claimed records that the constructor reserved the host, independently of any
	// registration mutation: an attempt that fails before its first write still
	// holds a claim that must be treated explicitly at teardown, not skipped.
	claimed bool
	// registrationAliases are the alias keys this attempt has put in play, tracked
	// from before the write: a committed insert whose confirmation failed must not
	// escape the deferred cleanup. The cleanup withdraws them before anything else,
	// because a failed intermediate state can leave the host registered under an
	// alias that WMCO keeps alive while the pool-address deconfiguration alone
	// would never observe it.
	registrationAliases []string
	// hostTeardownProven records positive evidence that the host's Node teardown
	// happened under this attempt's control (an identity-tracked reset or the
	// no-Node-remains wait), or was already the pool's own trusted retry-handoff
	// state at adoption. A skipped deconfigure in cleanup requires it.
	hostTeardownProven bool
	// hostConfiguredProven records that this attempt verified a configured host
	// through the configured-state probe: only then does the cleanup require the
	// configured-host prerequisite for the pool-address withdrawal. A failed
	// bootstrap never proves it, and its withdrawal must not get stuck behind the
	// probe.
	hostConfiguredProven bool
	// hostConfiguredReceived records that the attempt received the host already
	// configured: the registration present and a converged Ready Node. Such a
	// registration is not this attempt's own unfinished write, so the cleanup
	// must withdraw it through the full configured-host probe like the merge
	// base did -- the probe-tolerant silent withdrawal is reserved for
	// registrations this attempt inserted. The flag is spent once the attempt
	// deconfigures the host: a later failed bootstrap then legitimately uses the
	// tolerant path again.
	hostConfiguredReceived bool
	// deconfiguredProof, when wired by a spec, gates the ownership release on a
	// direct host-side deconfiguration check (services, directories, networks).
	// The proof runs once in cleanup after the registrations are withdrawn.
	deconfiguredProof func(context.Context) error
	// deconfiguredProofPassed records that the wired proof already succeeded in the
	// spec body, so the deferred cleanup does not repeat it.
	deconfiguredProofPassed bool
}

// Only the existing dedicated three-address handoff is supported. The explicitly
// disposable host is selected so reusable hosts remain untouched. The lifecycle-owner
// annotation carries jobID:attemptID like the pool record's test-id: a previous attempt
// of this same job may be adopted again -- a failed or interrupted cleanup retains its
// reservation, and punishing every later spec of the same job for it would strand the
// pool behind one transient failure. Ownership from a different job still blocks
// adoption.
func suppliedHost(pool, instances *corev1.ConfigMap, jobID string) (string, string, string, error) {
	if pool.UID == "" || instances.UID == "" || len(pool.Data) != 3 || (len(instances.Data) != 3 && len(instances.Data) != 2 && len(instances.Data) != 4) {
		return "", "", "", fmt.Errorf("expected three supplied address records and two to four existing registrations with object UIDs")
	}
	if owner := pool.Annotations[lifecycleOwner]; owner != "" && !strings.HasPrefix(owner, jobID+":") {
		return "", "", "", fmt.Errorf("existing BYOH lifecycle ownership from another job prevents adoption of %s", pool.Name)
	}
	if owner := instances.Annotations[lifecycleOwner]; owner != "" && !strings.HasPrefix(owner, jobID+":") {
		return "", "", "", fmt.Errorf("existing BYOH lifecycle ownership from another job prevents adoption of %s", instances.Name)
	}
	// A reservation marked for teardown means its cleanup could not prove the host
	// clean. Same-job adoption is refused too: an unproven host must never be
	// handed to a later spec with a clean conscience; Terraform owns its
	// destruction. The one exception is the duplicate-registration window, whose
	// marker is stamped by construction with every alias insertion: its exact shape
	// is validated again after the records parse.
	if pool.Annotations[lifecycleTeardown] != "" || instances.Annotations[lifecycleTeardown] != "" {
		marker := pool.Annotations[lifecycleTeardown]
		if marker == "" {
			marker = instances.Annotations[lifecycleTeardown]
		}
		alias := pool.Annotations[lifecycleDNSAlias]
		aliasLive := false
		if alias != "" {
			_, aliasLive = instances.Data[alias]
		}
		dualWindow := strings.HasPrefix(marker, jobID+":") && aliasLive && len(instances.Data) == 4
		if !dualWindow {
			return "", "", "", fmt.Errorf("reservation is marked for Terraform teardown after an unproven cleanup; refusing adoption")
		}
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
		} else if address == "" || len(address) > 253 || !dnsNamePattern.MatchString(address) {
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
	if disposable != 1 || len(instances.Data) < 2 || len(instances.Data) > 4 {
		return "", "", "", fmt.Errorf("expected two reusable hosts, one designated disposable host, and a valid retry registration set")
	}
	// No registration outside the supplied pool addresses is adoptable, with one
	// exact exception: the duplicate-registration window of the DNS case, where the
	// reserved host is registered under its recorded alias alongside its pool
	// address with this job's non-adoptable marker. That shape is a resumable
	// in-flight state; anything else means the host is configured by a foreign
	// actor or a cleanup failed, and adopting it would strand the pool.
	aliases := 0
	for registration := range instances.Data {
		if _, supplied := pool.Data[registration]; supplied {
			continue
		}
		aliases++
		if aliases > 1 || registration != pool.Annotations[lifecycleDNSAlias] ||
			!strings.HasPrefix(instances.Annotations[lifecycleTeardown], jobID+":") ||
			instances.Data[selected] == "" {
			return "", "", "", fmt.Errorf("registration %s is not a supplied pool address", registration)
		}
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
	cm := core.ConfigMaps(winc.WMCONamespace)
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
	// The deconfigured retry host is the pool's own trusted handoff state: its
	// teardown was proven by the attempt that handed it over, so a cleanup that
	// changed nothing may treat the deconfiguration as done.
	f.hostTeardownProven = f.retryAdoption && f.node == nil
	if f.node == nil && !f.retryAdoption {
		return nil, fmt.Errorf("selected supplied host is not a converged Ready BYOH Node")
	}
	if f.node != nil && !suppliedNodeReady(f.node) {
		return nil, fmt.Errorf("selected supplied host is not a converged Ready BYOH Node")
	}
	if f.node != nil {
		f.initialUID = f.node.UID
		// A Ready Node over an existing registration means the host arrived
		// configured: its withdrawal later must run the configured-host probe,
		// exactly like the merge base's deconfigure did.
		f.hostConfiguredReceived = true
	}
	// suppliedHost admits the resumable duplicate-registration window for any
	// lifecycle of this job: record the adopted alias and the duplicate mode so
	// EVERY flow can unwind the dual state, the ordinary specs included. Without
	// this, an ordinary spec's pool-only withdrawal strands behind the
	// alias-held Node and its cleanup cannot withdraw an untracked alias.
	if alias := f.pool.Annotations[lifecycleDNSAlias]; alias != "" && alias != f.address {
		if _, aliasLive := f.instances.Data[alias]; aliasLive {
			f.duplicateRegistration = true
			f.registrationAliases = append(f.registrationAliases, alias)
			e2e.Logf("BYOH lifecycle: adopted the live alias registration %s of host %s; the dual state is unwound in withdrawal order", alias, f.address)
		}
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
	// The pre-claim snapshot is kept for the rollback below: the pool claim and
	// the instances ownership transfer are a two-object handoff, and a transfer
	// failure must not leave the claim stranded when no lifecycle is returned.
	preClaim := f.pool.DeepCopy()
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
		updated, transferErr := cm.Update(ctx, claimed, metav1.UpdateOptions{})
		if transferErr == nil && (updated.UID != f.instances.UID || updated.Annotations[lifecycleOwner] != f.owner || !maps.Equal(updated.Data, f.instances.Data)) {
			// The update response was fine but the readback guard was not: name the
			// failing guard instead of wrapping the nil update error.
			transferErr = fmt.Errorf("instances ownership transfer conflicted; UID=%s owner=%s dataEqual=%t", updated.UID, updated.Annotations[lifecycleOwner], maps.Equal(updated.Data, f.instances.Data))
		}
		if transferErr != nil {
			// Roll the pool claim back to its pre-claim shape: the constructor
			// returns no lifecycle, so no DeferCleanup can unwind the claim, and a
			// stranded allocation would survive until the job ends. The rollback
			// runs against the committed claim's resource version; a rollback
			// failure joins the error, and the reservation stays same-job
			// adoptable either way.
			rolledBack := f.pool.DeepCopy()
			rolledBack.Annotations = preClaim.Annotations
			rolledBack.Data[f.address] = preClaim.Data[f.address]
			if _, rbErr := cm.Update(ctx, rolledBack, metav1.UpdateOptions{}); rbErr != nil {
				return nil, errors.Join(fmt.Errorf("instances ownership transfer failed and the pool claim rollback also failed; the reservation stays claimed for same-job adoption"), transferErr, rbErr)
			}
			return nil, errors.Join(fmt.Errorf("instances ownership transfer failed; the pool claim was rolled back"), transferErr)
		}
		f.instances = updated
		e2e.Logf("BYOH lifecycle: transferred registration ownership from previous attempt %s for host %s", previous, f.address)
	}
	// The claim exists independently of any mutation: pool annotation, allocation
	// record, and the transferred registration ownership are held from here on.
	f.claimed = true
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
	found, err := f.nodeForAddress(ctx, f.address, f.addressType)
	if err != nil {
		return nil, err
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

// nodeAddressMatches reports whether a Node address entry publishes the wanted
// registration address under its type. DNS registrations may appear as either
// InternalDNS or the plain Hostname: Amazon EC2 reports the internal hostname as
// the instance's address, and a DNS-registered BYOH Node can carry it under either
// type depending on how kubelet published its addresses.
func nodeAddressMatches(address corev1.NodeAddress, wanted, addressType string) bool {
	if address.Address != wanted {
		return false
	}
	switch addressType {
	case "ip":
		return address.Type == corev1.NodeInternalIP
	case "dns":
		return address.Type == corev1.NodeInternalDNS || address.Type == corev1.NodeHostName
	}
	return false
}

// dnsNamePattern is the DNS allow-list for registration keys and DNS-typed
// producer records: an RFC 1123 name of dot-separated labels -- ASCII letters,
// digits and hyphens, each 1-63 characters long, neither starting nor ending
// with a hyphen. It is deliberately stricter than the SSH relay pattern: a
// windows-instances key is a ConfigMap data key and a registration address,
// never an SSH endpoint, so address forms only the SSH transport understands
// (port or zone suffixes, underscores) are rejected here. An invalid recorded
// alias therefore falls back to the bootstrap re-derivation instead of
// reaching the API as a key it would reject.
var dnsNamePattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

// registrationAddressType classifies a windows-instances registration key under the
// producer records' rules: a canonical IPv4 address is an IP registration, any other
// valid DNS name is a DNS registration.
func registrationAddressType(key string) (string, error) {
	if ip := net.ParseIP(key); ip != nil {
		if ip.To4() == nil || ip.String() != key {
			return "", fmt.Errorf("registration key %s is not a canonical IPv4 address", key)
		}
		return "ip", nil
	}
	if key == "" || len(key) > 253 || !dnsNamePattern.MatchString(key) {
		return "", fmt.Errorf("registration key %s is not a valid DNS name", key)
	}
	return "dns", nil
}

// nodeForAddress finds the BYOH Node that publishes the given registration address.
// It is the address-parameterized core of selectedNode: the pool address and any DNS
// alias of the reserved host are discovered through the same ambiguity and BYOH
// checks, so DNS registrations cannot discover a foreign or ambiguous Node. A Node
// publishing the address under both InternalDNS and Hostname matches once: only a
// second, distinct Node is ambiguous.
func (f *suppliedBYOHLifecycle) nodeForAddress(ctx context.Context, wanted, addressType string) (*corev1.Node, error) {
	nodes, err := f.core.Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var found *corev1.Node
	for i := range nodes.Items {
		node := &nodes.Items[i]
		matches := false
		for _, address := range node.Status.Addresses {
			if nodeAddressMatches(address, wanted, addressType) {
				matches = true
				break
			}
		}
		if !matches {
			continue
		}
		if found != nil || node.UID == "" || node.Labels["kubernetes.io/os"] != "windows" || len(node.OwnerReferences) != 0 || node.Annotations["machine.openshift.io/machine"] != "" {
			return nil, fmt.Errorf("ambiguous or non-BYOH Node for selected address")
		}
		if node.Labels[byohLabel] != "true" && (f.instances.Annotations[lifecycleOwner] != f.owner || f.instances.Data[wanted] != "username="+f.username) {
			return nil, fmt.Errorf("selected Node is not BYOH and not being configured by this attempt")
		}
		found = node
	}
	return found, nil
}

func (f *suppliedBYOHLifecycle) noWorkloads(ctx context.Context) error {
	var last error
	err := wait.PollUntilContextTimeout(ctx, f.noWorkloadsPollInterval, f.noWorkloadsPollTimeout, true, func(ctx context.Context) (bool, error) {
		if err := f.noWorkloadsOnce(ctx, nil); err != nil {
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
// on it. extraHostNames extends the bound-pod check to Nodes resolved by address
// views when no identity is tracked: a late or partially bootstrapped Node that
// publishes one of the host's addresses must not be invisible to the guard.
func (f *suppliedBYOHLifecycle) noWorkloadsOnce(ctx context.Context, extraHostNames map[string]bool) error {
	hostNames := extraHostNames
	if hostNames == nil {
		hostNames = map[string]bool{}
	}
	if f.node != nil {
		hostNames[f.node.Name] = true
	}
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
		if hostNames[pod.Spec.NodeName] {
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
	pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if pool.UID != f.pool.UID || pool.Annotations[lifecycleOwner] != f.owner || pool.Data[f.address] != f.pool.Data[f.address] {
		return fmt.Errorf("selected host reservation changed; refusing mutation")
	}
	return nil
}

// poolReleasedShape reports whether the live pool is in exactly this attempt's
// committed released shape: same UID and records, owner and teardown markers
// cleared, recorded DNS alias unchanged. The release may have landed while its
// response was lost; every read path a cleanup retry performs accepts the shape,
// so the retry reaches releaseOwnership, which performs the same acceptance
// before discharging the claim. Writes never accept it.
func poolReleasedShape(pool, cached *corev1.ConfigMap) bool {
	if pool == nil || cached == nil {
		return false
	}
	return pool.UID == cached.UID && maps.Equal(pool.Data, cached.Data) &&
		pool.Annotations[lifecycleOwner] == "" && pool.Annotations[lifecycleTeardown] == "" &&
		pool.Annotations[lifecycleDNSAlias] == cached.Annotations[lifecycleDNSAlias]
}

// authorityUnlessReleased is the read-side counterpart of authority: a cleanup
// retry after this attempt's committed release must still be able to verify the
// instances snapshot and reach releaseOwnership, although the release cleared
// the pool's owner marker. Mutation paths keep the strict authority.
func (f *suppliedBYOHLifecycle) authorityUnlessReleased(ctx context.Context) error {
	pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if poolReleasedShape(pool, f.pool) {
		return nil
	}
	return f.authority(ctx)
}

func (f *suppliedBYOHLifecycle) setRegistration(ctx context.Context, present bool) error {
	return f.setRegistrationKey(ctx, f.address, present)
}

// setRegistrationKey writes or removes one registration key of the reserved host: the
// pool address for IP registrations, or a DNS alias of it. Every guard of the
// pool-address flow applies unchanged -- authority, ownership, readback, workload
// safety -- and the cached instances snapshot tracks alias mutations the same way,
// so cleanup and release stay consistent whichever key was used.
func (f *suppliedBYOHLifecycle) setRegistrationKey(ctx context.Context, key string, present bool) error {
	if err := f.authority(ctx); err != nil {
		return err
	}
	cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cm.UID != f.instances.UID || !maps.Equal(cm.Data, f.instances.Data) || cm.Annotations[lifecycleOwner] != f.instances.Annotations[lifecycleOwner] ||
		cm.Annotations[lifecycleTeardown] != f.instances.Annotations[lifecycleTeardown] {
		return fmt.Errorf("registration set or ownership changed; refusing update")
	}
	if err := f.authority(ctx); err != nil {
		return err
	}
	if key == f.address {
		// The pool-address registration keeps the exact selectedNode view, including
		// the retained-Node identity checks.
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
	} else {
		// An alias key: it must never be a pool key other than the reserved
		// address -- writing one would overwrite another pool host's registration
		// and read back as confirmed.
		if _, reserved := f.pool.Data[key]; reserved {
			return fmt.Errorf("alias %s is another pool host's registration key", key)
		}
		// An alias key: the Node check runs against the alias's own address view,
		// and an insertion additionally refuses while the reserved host is still a
		// Node under its pool address, so WMCO never observes two live
		// registrations of one host. The duplicate-registration mode suspends both
		// refusals: creating that exact dual state is the point of OCP-42516, and
		// WMCO tears the first bootstrap down and converges under the last key.
		addressType, err := registrationAddressType(key)
		if err != nil {
			return err
		}
		node, err := f.nodeForAddress(ctx, key, addressType)
		if err != nil {
			return err
		}
		if present && node != nil && !f.duplicateRegistration {
			return fmt.Errorf("host is still registered as a Node under %s", key)
		}
		if present && !f.duplicateRegistration {
			physical, err := f.selectedNode(ctx)
			if err != nil {
				return err
			}
			if physical != nil {
				return fmt.Errorf("host is still registered as a Node under its pool address")
			}
		}
		if !present && f.node == nil {
			f.node = node
			if f.node == nil {
				// The workload guard below refuses bound Pods through the
				// tracked Node. When the Node does not (yet) publish the
				// alias, resolve it through the pool-address view instead,
				// under the reservation's own address type: otherwise the
				// guard is skipped on exactly the withdrawal that removes
				// the alias, and a bound Pod would be drained unrefused.
				resolved, resolveErr := f.hostNodeOfAddress(ctx, f.address, f.addressType)
				if resolveErr != nil {
					return resolveErr
				}
				f.node = resolved
			}
		}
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
		wanted.Data[key] = "username=" + f.username
	} else {
		delete(wanted.Data, key)
	}
	if key != f.address && present && !slices.Contains(f.registrationAliases, key) {
		// The write may commit even when its confirmation fails: track the intent
		// now, so the deferred cleanup always reconciles the worst case.
		f.registrationAliases = append(f.registrationAliases, key)
	}
	if f.deconfiguredProof != nil || (key != f.address && present) {
		// The non-adoptable marker rides with the first write of a proof-gated
		// lifecycle and with every alias insertion: from the first mutation until
		// the verified cleanup releases, no later constructor may adopt the
		// reservation, whichever step fails. Proof-less lifecycles keep the legacy
		// same-job-adoptable retain semantics.
		wanted.Annotations[lifecycleTeardown] = f.owner
	}
	f.mutated = true
	// The cached instances snapshot keeps the last confirmed state; the pending
	// mutation stays in wanted, separate from it until the readback distinguishes
	// committed from not-landed.
	_, updateErr := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, wanted, metav1.UpdateOptions{})
	// Read back even an error: a lost response is not proof that the update did not
	// happen, and an ambiguous answer must not leak a pending mutation into the
	// cache. The readback runs under a bounded child context so transient read
	// failures resolve by retry while a cancellation exits immediately, including
	// any in-flight read.
	readCtx, cancelRead := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRead()
	var current *corev1.ConfigMap
	var readErr error
	for {
		current, readErr = f.core.ConfigMaps(winc.WMCONamespace).Get(readCtx, suppliedInstances, metav1.GetOptions{})
		if readErr == nil || readCtx.Err() != nil {
			break
		}
		select {
		case <-readCtx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	if readCtx.Err() != nil {
		current, readErr = nil, errors.Join(readErr, readCtx.Err())
	}
	// Committed and confirmed: adopt the result as the new confirmed state.
	if readErr == nil && current.UID == wanted.UID && maps.Equal(current.Data, wanted.Data) &&
		current.Annotations[lifecycleOwner] == f.owner &&
		current.Annotations[lifecycleTeardown] == wanted.Annotations[lifecycleTeardown] {
		f.instances = current
		// Every confirmed registration change moved the host: prior teardown
		// evidence, any passed direct proof, and the configured-host proof are
		// stale. The alias stays tracked until the removal wait proves the Node
		// is gone.
		f.hostTeardownProven = false
		f.deconfiguredProofPassed = false
		f.hostConfiguredProven = false
		return nil
	}
	// Demonstrably not landed: the live ConfigMap is still the last confirmed state,
	// the intended mutation stays pending outside the cache, and a retry proceeds
	// under the ordinary guards.
	if readErr == nil && current.UID == cm.UID && maps.Equal(current.Data, cm.Data) &&
		current.Annotations[lifecycleOwner] == cm.Annotations[lifecycleOwner] &&
		current.Annotations[lifecycleTeardown] == cm.Annotations[lifecycleTeardown] {
		return errors.Join(fmt.Errorf("registration update did not arrive; the mutation remains pending"), updateErr)
	}
	// Uncertain: keep the last confirmed state and refuse to proceed on it.
	return errors.Join(fmt.Errorf("registration update not confirmed; reservation retained"), updateErr, readErr)
}

// expectedWithdrawalAnnotations reports whether the live windows-instances
// annotations are consistent with this attempt's own state at an absent-key
// reconciliation. Three outcomes are its own; anything else is foreign drift
// and is adopted by no one. The live annotations equal the last confirmed
// state -- the key was never written, or a previous confirmed cycle already
// withdrew it -- or they are the exact result of this attempt's own
// committed-but-unconfirmed withdrawal, whose bounded readback expired after
// the write landed: that write stamps this attempt's ownership, plus the
// teardown marker a proof-gated lifecycle's withdrawal also stamps -- or
// they are the exact result of this attempt's own committed instances
// release: the owner and teardown markers cleared, everything else intact.
func (f *suppliedBYOHLifecycle) expectedWithdrawalAnnotations(live map[string]string) bool {
	if maps.Equal(f.instances.Annotations, live) {
		return true
	}
	expected := maps.Clone(f.instances.Annotations)
	if expected == nil {
		expected = map[string]string{}
	}
	expected[lifecycleOwner] = f.owner
	if f.deconfiguredProof != nil {
		expected[lifecycleTeardown] = f.owner
	}
	if maps.Equal(expected, live) {
		return true
	}
	// This attempt's own committed instances release: the owner and teardown
	// markers are cleared, everything else intact. A repeated cleanup pass
	// after the lost response accepts it; a foreign marker is anything else.
	released := maps.Clone(f.instances.Annotations)
	if released == nil {
		released = map[string]string{}
	}
	delete(released, lifecycleOwner)
	delete(released, lifecycleTeardown)
	return maps.Equal(released, live)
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
		if err := f.authorityUnlessReleased(ctx); err != nil {
			return false, err
		}
		cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if cm.UID != f.instances.UID || !maps.Equal(cm.Data, f.instances.Data) || (cm.Annotations[lifecycleOwner] != f.owner && cm.Annotations[lifecycleOwner] != "") {
			// The owner marker may be intact (normal teardown) or cleared by this
			// attempt's own committed instances release; a foreign marker is refused.
			return false, fmt.Errorf("registration changed during WMCO teardown")
		}
		node, err := f.core.Nodes().Get(ctx, expectedName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			f.node = nil
			// Positive teardown evidence under this attempt's control: the Node this
			// attempt tracked is gone from the API by identity.
			f.hostTeardownProven = true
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
		if f.duplicateRegistration && len(f.registrationAliases) > 0 {
			// This lifecycle adopted the resumable dual-registration window: the
			// host is registered under both its pool address and its alias, and
			// a pool-only withdrawal would strand behind the alias-held Node.
			// Unwind in withdrawal order -- the pool key silently first, the
			// alias fully after -- so the host is genuinely deconfigured before
			// this spec registers it.
			if err := f.withdrawRegistrationSilent(ctx, f.address); err != nil {
				return fmt.Errorf("failed to unwind the adopted pool-address registration: %w", err)
			}
			for len(f.registrationAliases) > 0 {
				if err := f.withdrawRegistration(ctx, f.registrationAliases[0]); err != nil {
					return fmt.Errorf("failed to unwind the adopted alias registration: %w", err)
				}
			}
			// Both registrations are gone and the Node identity is no longer
			// held: a later registration that fails before a Node appears must
			// not route cleanup through the configured-host probe. A failed
			// unwind returns above with the flag preserved.
			f.hostConfiguredReceived = false
			return nil
		}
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
	if err := f.authorityUnlessReleased(ctx); err != nil {
		return nil, err
	}
	cm, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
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

// deconfigure removes the pool-address registration and waits for WMCO to delete the
// Node. It is resumable: an earlier attempt may already have removed the registration,
// in which case the host is no longer required to be configured and only the
// Node-removal wait repeats.
func (f *suppliedBYOHLifecycle) deconfigure(ctx context.Context) error {
	return f.deconfigureKey(ctx, f.address)
}

// deconfigureKey is the key-parameterized form of deconfigure: the pool address or a
// DNS alias of the reserved host can be withdrawn with the same resumable semantics.
func (f *suppliedBYOHLifecycle) deconfigureKey(ctx context.Context, key string) error {
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	if _, registered := cm.Data[key]; registered {
		if err := f.assertHostConfigured(ctx); err != nil {
			return err
		}
		if err := f.setRegistrationKey(ctx, key, false); err != nil {
			return err
		}
	} else {
		// The live state must differ from the last confirmed one only by the
		// withdrawal of this key: a reusable host's entry touched, a foreign key
		// appearing, or any annotation drift is adopted by no one -- the reset wait
		// compares against this snapshot, so accepting the drift would hide it.
		// The annotation check also accepts the exact result of this attempt's own
		// committed-but-unconfirmed withdrawal, whose readback may have expired
		// after the write landed: refusing it would strand the cleanup behind a
		// state this attempt itself produced.
		expectedData := maps.Clone(f.instances.Data)
		delete(expectedData, key)
		if !maps.Equal(expectedData, cm.Data) {
			return fmt.Errorf("registration state changed beyond the withdrawn %s; refusing the live state", key)
		}
		if !f.expectedWithdrawalAnnotations(cm.Annotations) {
			return fmt.Errorf("registration annotations changed while withdrawing %s; refusing the live state", key)
		}
		// Keep the cached registration equal to the live one so reset can detect changes.
		f.instances = cm
	}
	if err := f.reset(ctx); err != nil {
		return err
	}
	// The host is now positively deconfigured under this attempt's control: any
	// received-configured state is spent, and a later failed bootstrap of this
	// same attempt legitimately uses the probe-tolerant withdrawal again.
	f.hostConfiguredReceived = false
	return nil
}

func (f *suppliedBYOHLifecycle) register(ctx context.Context) error {
	return f.registerKey(ctx, f.address)
}

// registerKey inserts the given registration key -- the pool address or a DNS alias
// of the reserved host -- and waits for the fresh Ready Node that WMCO creates for
// it. The wait matches Node addresses under the key's own type, so a DNS
// registration converges on the Node that publishes the DNS name. The pool-address
// path keeps the guarded selectedNode lookup it always used; only alias keys use the
// address-view lookup.
func (f *suppliedBYOHLifecycle) registerKey(ctx context.Context, key string) error {
	addressType, err := registrationAddressType(key)
	if err != nil {
		return err
	}
	if err := f.setRegistrationKey(ctx, key, true); err != nil {
		return err
	}
	lookup := func(ctx context.Context) (*corev1.Node, error) {
		if key == f.address {
			return f.selectedNode(ctx)
		}
		return f.nodeForAddress(ctx, key, addressType)
	}
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 20*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := f.authority(ctx); err != nil {
			return false, err
		}
		node, err := lookup(ctx)
		if err != nil || node == nil {
			return false, err
		}
		if node.UID == f.initialUID && !f.duplicateRegistration {
			// Only the single-registration flows demand a fresh UID against the
			// inherited identity. WMCO treats two records of one host as one
			// host: the duplicate registration converges on the existing Ready
			// Node rather than re-bootstrapping it, so the duplicate flow
			// accepts the retained identity (and a fresh one, should a
			// replacement ever occur).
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
	if f.initialUID == "" {
		// A deconfigured handoff carried no inherited identity: the Node this
		// registration converged on becomes the baseline identity for the
		// freshness checks of any later registration. Without recording it, the
		// empty initialUID never matches and those checks would silently accept
		// the first bootstrap's Node again.
		f.initialUID = f.node.UID
	}
	// This attempt verified a configured host: only now does the cleanup require
	// the configured-host prerequisite for the pool-address withdrawal.
	f.hostConfiguredProven = true
	e2e.Logf("BYOH lifecycle: registration %s converged on host %s with new Ready Node UID %s", key, f.address, f.node.UID)
	return nil
}

// withdrawRegistration removes a registration key this attempt owns, without the
// configured-host prerequisite of deconfigureKey: a partially bootstrapped host
// never satisfies the configured probe, yet the deferred cleanup must still be able
// to withdraw the key and let WMCO abandon the half configuration. A pending,
// unconfirmed insertion is reconciled first: its committed result may be live while
// the last confirmed cache predates it, and the withdrawal must proceed under the
// ordinary guards instead of refusing that difference forever. When no Node was
// captured, the wait tolerates a Node that never existed and requires instead that
// no Node of this host remains in any view.
// reconcilePendingAliasInsertions adopts alias insertions this attempt wrote
// whose confirmation never arrived. The pending-insertion checks mirror the
// alias withdrawal's own reconcile: a missing or foreign owner or teardown
// marker is not this attempt's write and is refused rather than adopted.
func (f *suppliedBYOHLifecycle) reconcilePendingAliasInsertions(ctx context.Context) error {
	if len(f.registrationAliases) == 0 {
		return nil
	}
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	for _, alias := range f.registrationAliases {
		if _, registered := cm.Data[alias]; !registered {
			continue
		}
		if _, cached := f.instances.Data[alias]; cached {
			continue
		}
		if cm.UID != f.instances.UID {
			return fmt.Errorf("registration %s changed while reconciling; refusing to adopt", alias)
		}
		if cm.Annotations[lifecycleTeardown] != f.owner {
			return fmt.Errorf("registration %s lacks this attempt's teardown marker; refusing to adopt", alias)
		}
		if cm.Annotations[lifecycleOwner] != f.owner {
			return fmt.Errorf("registration %s was not written under this attempt's ownership; refusing to adopt", alias)
		}
		pending := f.instances.DeepCopy()
		pending.Data[alias] = "username=" + f.username
		if !maps.Equal(pending.Data, cm.Data) {
			return fmt.Errorf("registration %s changed beyond this attempt's pending insertion; refusing to adopt", alias)
		}
		f.instances = cm
		e2e.Logf("BYOH lifecycle: reconciled the pending insertion of %s before the pool-key withdrawal", alias)
	}
	return nil
}

// reconcilePendingAliasWithdrawals adopts the live registration snapshot when
// the only delta from the last confirmed one is this attempt's own committed
// alias withdrawals: the write may have landed while its confirmation was
// lost, leaving the cached snapshot carrying an alias the live ConfigMap no
// longer has. The pool-key withdrawal's data-equality guard would refuse
// every retry against that stale snapshot, so the live state is adopted
// here instead. The UID, marker and full-data checks are the ones the
// withdrawal itself performs, and the alias stays tracked: the alias
// withdrawal that follows still reaches the Node-removal wait and only
// then untracks it.
func (f *suppliedBYOHLifecycle) reconcilePendingAliasWithdrawals(ctx context.Context) error {
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	pending := maps.Clone(f.instances.Data)
	changed := false
	for _, alias := range f.registrationAliases {
		if _, live := cm.Data[alias]; live {
			continue
		}
		if _, cached := f.instances.Data[alias]; !cached {
			continue
		}
		delete(pending, alias)
		changed = true
	}
	if !changed {
		return nil
	}
	if !maps.Equal(pending, cm.Data) {
		return fmt.Errorf("registration changed beyond this attempt's pending alias withdrawal; refusing the live state")
	}
	if !f.expectedWithdrawalAnnotations(cm.Annotations) {
		return fmt.Errorf("registration annotations changed while reconciling the pending alias withdrawal; refusing the live state")
	}
	f.instances = cm
	e2e.Logf("BYOH lifecycle: reconciled the pending alias withdrawal before the pool-key withdrawal")
	return nil
}

// trackResumedAlias records an alias a previous attempt of this spec already
// converged: registerKey is the only registration path that tracks an alias for
// the cleanup, and the resumed flow skips it, so without this a later failure
// would strand the DNS key on the host.
func (f *suppliedBYOHLifecycle) trackResumedAlias(alias string) {
	if !slices.Contains(f.registrationAliases, alias) {
		f.registrationAliases = append(f.registrationAliases, alias)
	}
}

func (f *suppliedBYOHLifecycle) withdrawRegistration(ctx context.Context, key string) error {
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	if _, registered := cm.Data[key]; registered {
		if _, cached := f.instances.Data[key]; !cached {
			// The live delta over the last confirmed cache must be exactly this
			// attempt's pending insertion: the intended write -- the reserved
			// username under the tracked alias, carrying this attempt's teardown
			// marker, which the insertion writes in the same ConfigMap update as
			// the alias. A missing marker is as much a mismatch as a foreign one:
			// no state this attempt produced can lack it, so the reconciliation
			// refuses instead of withdrawing a registration it never wrote.
			if cm.Annotations[lifecycleTeardown] != f.owner {
				return fmt.Errorf("registration %s lacks this attempt's teardown marker; refusing to withdraw", key)
			}
			if cm.Annotations[lifecycleOwner] != f.owner {
				return fmt.Errorf("registration %s was not written under this attempt's ownership; refusing to withdraw", key)
			}
			pending := f.instances.DeepCopy()
			pending.Data[key] = "username=" + f.username
			if !maps.Equal(pending.Data, cm.Data) {
				return fmt.Errorf("registration %s changed beyond this attempt's pending mutation; refusing to withdraw", key)
			}
			f.instances = cm
			e2e.Logf("BYOH lifecycle: reconciled the pending insertion of %s before its withdrawal", key)
		}
		if err := f.setRegistrationKey(ctx, key, false); err != nil {
			return err
		}
	} else {
		// The live registration state must differ from the last confirmed one only
		// by the withdrawal of this alias: a reusable host's entry removed or
		// altered, or any other drift, is adopted by no one -- the later release
		// comparison and the pool-key allowlist cannot catch it once this snapshot
		// is accepted. The annotation check also accepts the exact result of this
		// attempt's own committed-but-unconfirmed withdrawal, whose readback may
		// have expired after the write landed.
		expectedData := maps.Clone(f.instances.Data)
		delete(expectedData, key)
		if !maps.Equal(expectedData, cm.Data) {
			return fmt.Errorf("registration state changed beyond the withdrawn alias %s; refusing the live state", key)
		}
		if !f.expectedWithdrawalAnnotations(cm.Annotations) {
			return fmt.Errorf("registration annotations changed while withdrawing %s; refusing the live state", key)
		}
		// Keep the cached registration equal to the live one so the wait detects changes.
		f.instances = cm
	}
	if f.node == nil {
		if err := f.waitForNoHostNode(ctx, key); err != nil {
			return err
		}
	} else if err := f.reset(ctx); err != nil {
		return err
	}
	// The removal is proven: only now does the alias leave the tracking. A failed
	// wait keeps it tracked, with the Node identity retained for the retry.
	f.registrationAliases = slices.DeleteFunc(f.registrationAliases, func(alias string) bool { return alias == key })
	return nil
}

// hostNodeOfAddress finds the Node publishing the wanted address for teardown
// waits, without the registration-strict BYOH gate: a Node mid-teardown may have
// already lost the BYOH label and still publish the host's address, and that is
// exactly a removal that is not yet complete -- never a discovery result to adopt
// or mutate. Two distinct matching Nodes remain an error.
func (f *suppliedBYOHLifecycle) hostNodeOfAddress(ctx context.Context, wanted, addressType string) (*corev1.Node, error) {
	nodes, err := f.core.Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var found *corev1.Node
	for i := range nodes.Items {
		node := &nodes.Items[i]
		for _, address := range node.Status.Addresses {
			if nodeAddressMatches(address, wanted, addressType) {
				if found != nil {
					return nil, fmt.Errorf("ambiguous or non-BYOH Node for selected address")
				}
				found = node
				break
			}
		}
	}
	return found, nil
}

// nodePublishesAddress reports whether a Node from a snapshot publishes the
// wanted address under its view type, without any BYOH-label gate: the teardown
// proof only needs to know that a Node of the host still exists.
func nodePublishesAddress(node *corev1.Node, wanted, addressType string) bool {
	for _, address := range node.Status.Addresses {
		if nodeAddressMatches(address, wanted, addressType) {
			return true
		}
	}
	return false
}

// waitForNoHostNode waits until no Node of the reserved host remains, matched by the
// alias view and the pool-address view -- the latter under the reservation's own
// address type, because a DNS-typed reservation publishes its pool address as
// InternalDNS or Hostname, never as an InternalIP: a partially bootstrapped host may
// never have produced a Node object, so the wait passes only on a positive absence,
// and a late bootstrap that surfaces a Node keeps the cleanup waiting until WMCO
// removes it. A matching Node without the BYOH label counts as incomplete removal,
// not as an abort, and is neither adopted nor mutated.
func (f *suppliedBYOHLifecycle) waitForNoHostNode(ctx context.Context, key string) error {
	addressType, err := registrationAddressType(key)
	if err != nil {
		return err
	}
	views := []hostAddressView{{key, addressType}, {f.address, f.addressType}}
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 20*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := f.authorityUnlessReleased(ctx); err != nil {
			return false, err
		}
		// The workload guard runs before the Node list: it can wait out transient
		// unscheduled churn, and a Node that publishes a withdrawn address during
		// that wait must be seen by the list that certifies the absence -- the
		// list is the proof, so it must reflect the state at the proof moment,
		// not a snapshot taken before the guard waited. The guard is address-aware:
		// a workload bound to a Node publishing one of the host's address views is
		// refused even when no identity is tracked.
		if err := f.noWorkloadsOnHost(ctx, views); err != nil {
			return false, err
		}
		// Both address views are evaluated against one Node-list snapshot: a Node that
		// appears while address publication is still progressive must not slip
		// between two separate lookups and leave a false absence proof behind.
		nodes, err := f.core.Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for i := range nodes.Items {
			node := &nodes.Items[i]
			for _, view := range views {
				if !nodePublishesAddress(node, view.address, view.addressType) {
					continue
				}
				e2e.Logf("BYOH lifecycle: waiting for Node %s of host %s to disappear after the withdrawal of %s", node.Name, f.address, key)
				return false, nil
			}
		}
		// Positive teardown evidence without a tracked identity: no Node of this
		// host remains in either view, and nothing can schedule onto it.
		f.hostTeardownProven = true
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("no Node of host %s was confirmed absent for key %s: %w", f.address, key, err)
	}
	return nil
}

// hostAddressView is one address view of the reserved host: a registration key
// with its classified type, or the pool address under the reservation's type.
type hostAddressView struct {
	address     string
	addressType string
}

// noWorkloadsOnHost is the address-aware form of the workload guard: besides the
// identity-tracked bound-pod check, any pod bound to a Node publishing one of the
// host's address views is refused. The Node list is taken fresh inside every guard
// poll, so the resolved host set cannot go stale while the guard waits out churn.
func (f *suppliedBYOHLifecycle) noWorkloadsOnHost(ctx context.Context, views []hostAddressView) error {
	var last error
	err := wait.PollUntilContextTimeout(ctx, f.noWorkloadsPollInterval, f.noWorkloadsPollTimeout, true, func(ctx context.Context) (bool, error) {
		nodes, err := f.core.Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		hostNames := map[string]bool{}
		if f.node != nil {
			hostNames[f.node.Name] = true
		}
		for i := range nodes.Items {
			for _, view := range views {
				if nodePublishesAddress(&nodes.Items[i], view.address, view.addressType) {
					hostNames[nodes.Items[i].Name] = true
					break
				}
			}
		}
		if err := f.noWorkloadsOnce(ctx, hostNames); err != nil {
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

// withdrawRegistrationSilent removes a registration key without any Node-removal
// wait. Two flows need that: the duplicate-registration flow withdraws the
// pool-address key while the alias still holds the host (the Node legitimately
// survives, and only the alias withdrawal waits it out), and the
// bootstrap-tolerant cleanup uses it when the attempt never proved a configured
// host -- a failed bootstrap can leave the pool-address registration live on a
// half-configured host where the configured-host prerequisite would strand the
// withdrawal.
func (f *suppliedBYOHLifecycle) withdrawRegistrationSilent(ctx context.Context, key string) error {
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	if _, registered := cm.Data[key]; registered {
		if _, cached := f.instances.Data[key]; !cached {
			// A committed-but-unconfirmed insertion of this attempt's own write:
			// the temporary pool-address bootstrap can commit while its readback
			// expires, leaving the cache without the key and the equality guard
			// refusing the withdrawal forever. Reconcile the exact intended
			// write before withdrawing, exactly like the alias path does: the
			// write stamps this attempt's owner and, on a proof-gated lifecycle,
			// its teardown marker, so both annotations are part of the expected
			// delta and a missing or foreign marker is not this attempt's write.
			pending := f.instances.DeepCopy()
			pending.Data[key] = "username=" + f.username
			if pending.Annotations == nil {
				pending.Annotations = map[string]string{}
			}
			pending.Annotations[lifecycleOwner] = f.owner
			if f.deconfiguredProof != nil {
				pending.Annotations[lifecycleTeardown] = f.owner
			}
			if cm.UID != f.instances.UID || !maps.Equal(pending.Data, cm.Data) ||
				!maps.Equal(pending.Annotations, cm.Annotations) {
				return fmt.Errorf("registration %s changed beyond this attempt's pending insertion; refusing to withdraw", key)
			}
			f.instances = cm
			e2e.Logf("BYOH lifecycle: reconciled the pending insertion of %s before its withdrawal", key)
		}
		return f.setRegistrationKey(ctx, key, false)
	}
	// The live state must differ from the last confirmed one only by the
	// withdrawal of this key: anything else is adopted by no one, and the wait
	// that follows must not inherit the drift. The annotation check also accepts
	// the exact result of this attempt's own committed-but-unconfirmed
	// withdrawal, whose readback may have expired after the write landed:
	// refusing it would strand the tolerant cleanup behind a state this attempt
	// itself produced.
	expectedData := maps.Clone(f.instances.Data)
	delete(expectedData, key)
	if !maps.Equal(expectedData, cm.Data) {
		return fmt.Errorf("registration state changed beyond the withdrawn %s; refusing the live state", key)
	}
	if !f.expectedWithdrawalAnnotations(cm.Annotations) {
		return fmt.Errorf("registration annotations changed while withdrawing %s; refusing the live state", key)
	}
	// Keep the cached registration equal to the live one so later guards hold.
	f.instances = cm
	return nil
}

// markTeardown persists the refusal state for any later constructor: a reservation
// kept because the host's cleanliness was not proven must never be adopted by a
// later spec, same job or not. Annotations are the lifecycle-owned surface of both
// ConfigMaps; the Terraform-owned records are not touched.
func (f *suppliedBYOHLifecycle) markTeardown(ctx context.Context) error {
	for name, current := range map[string]*corev1.ConfigMap{suppliedPool: f.pool, suppliedInstances: f.instances} {
		if current.Annotations[lifecycleTeardown] != "" {
			continue
		}
		marked := current.DeepCopy()
		if marked.Annotations == nil {
			marked.Annotations = map[string]string{}
		}
		marked.Annotations[lifecycleTeardown] = f.owner
		updated, err := f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, marked, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		if updated.UID != current.UID || !maps.Equal(updated.Data, current.Data) || updated.Annotations[lifecycleTeardown] != f.owner {
			return fmt.Errorf("teardown marker update for %s was not confirmed", name)
		}
		if name == suppliedPool {
			f.pool = updated
		} else {
			f.instances = updated
		}
	}
	return nil
}

// releaseUnmutatedClaim treats the constructor's claim explicitly when the attempt
// never mutated anything: a host received in the released handoff shape is released
// back cleanly, and any other received shape stays claimed on purpose -- the next
// same-job attempt adopts it through the ordinary ownership transfer, with the
// reason logged instead of the claim being silently skipped.
func (f *suppliedBYOHLifecycle) releaseUnmutatedClaim(ctx context.Context) error {
	if !f.claimed || f.mutated {
		return nil
	}
	if f.node != nil || !f.hostTeardownProven || len(f.registrationAliases) > 0 {
		e2e.Logf("BYOH lifecycle: unmutated claim of host %s stays for same-job adoption", f.address)
		return nil
	}
	cm, err := f.registrationConfigMap(ctx)
	if err != nil {
		return err
	}
	if _, registered := cm.Data[f.address]; registered {
		// The initial registration is not ours to withdraw without a mutation
		// cycle: the claim stays, and the next attempt adopts it.
		e2e.Logf("BYOH lifecycle: unmutated claim of host %s stays: the received registration is still present", f.address)
		return nil
	}
	// A wired direct proof gates the unmutated release exactly as it gates the
	// mutated one. A handoff host whose cleanliness the previous spec could not
	// prove keeps no teardown marker, so the unproven state is invisible here:
	// releasing unread would hand the next attempt (or Terraform) a host the
	// previous spec retained on purpose. A passing proof releases; a failing
	// proof retains and marks the reservation.
	if f.deconfiguredProof != nil && !f.deconfiguredProofPassed {
		if err := f.deconfiguredProof(ctx); err != nil {
			if markErr := f.markTeardown(ctx); markErr != nil {
				return errors.Join(fmt.Errorf("deconfiguration proof failed and the teardown marker could not be persisted; unmutated claim of host %s remains allocated: %w", f.address, err), markErr)
			}
			return fmt.Errorf("deconfiguration proof failed; unmutated claim of host %s remains reserved for Terraform teardown: %w", f.address, err)
		}
		f.deconfiguredProofPassed = true
	}
	if err := f.releaseOwnership(ctx); err != nil {
		return err
	}
	e2e.Logf("BYOH lifecycle: released the unmutated claim of host %s", f.address)
	return nil
}

func (f *suppliedBYOHLifecycle) cleanup(ctx context.Context) error {
	if !f.mutated {
		return nil
	}
	// In the duplicate-registration flow the pool-address key goes first: while it
	// is still registered, the alias withdrawal's Node-removal wait can never
	// converge, so a failed attempt must unwind the dual state in withdrawal
	// order, silently for the pool key and fully for the alias.
	if f.duplicateRegistration {
		// A committed-but-unconfirmed alias insertion must be reconciled before
		// the pool-key withdrawal: that withdrawal's data-equality guard rejects
		// any live registration the cached snapshot does not carry -- including
		// this attempt's own pending alias -- and the alias withdrawal that
		// reconciles it runs only after the pool key is gone, so nothing else
		// would ever clear the mismatch.
		if err := f.reconcilePendingAliasInsertions(ctx); err != nil {
			return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
		}
		// A committed-but-unconfirmed alias withdrawal leaves the cache carrying
		// an alias the live ConfigMap no longer has; the pool-key withdrawal
		// below refuses its data-equality guard against that snapshot forever.
		// Reconcile the exact withdrawal first; the alias stays tracked so the
		// alias withdrawal that follows performs the Node-removal wait.
		if err := f.reconcilePendingAliasWithdrawals(ctx); err != nil {
			return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
		}
		if err := f.withdrawRegistrationSilent(ctx, f.address); err != nil {
			return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
		}
	}
	// A failed intermediate state can still hold an alias registration. It must be
	// withdrawn first: WMCO removes the Node only after every registration key is
	// gone, so the pool-address deconfiguration alone would stall behind an
	// invisible alias and leave the host registered. An alias stays in the list
	// until its removal is fully proven, so a failed wait retries with the Node
	// identity retained.
	for len(f.registrationAliases) > 0 {
		alias := f.registrationAliases[0]
		if err := f.withdrawRegistration(ctx, alias); err != nil {
			return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
		}
	}
	// Never recreate initial registrations or free an uncertain host. Terraform owns final destruction.
	if !f.cleanupDeconfigured {
		cm, err := f.registrationConfigMap(ctx)
		if err != nil {
			return err
		}
		if cm.Data[f.address] == "" && f.node == nil && f.hostTeardownProven {
			// The deconfiguration is positively proven: by this attempt's identity-
			// tracked reset, by the no-Node-remains wait above, or by the pool's own
			// retry-handoff state at adoption. The pool-address deconfiguration has
			// nothing left to do.
			f.cleanupDeconfigured = true
		} else if f.hostConfiguredProven || f.hostConfiguredReceived {
			// The withdrawal runs the configured-host probe: this attempt verified
			// the host configured, or received it configured (registration present
			// and a converged Ready Node). A received registration is not this
			// attempt's own unfinished write, so it must not bypass the probe the
			// merge base's deconfigure ran.
			if err := f.deconfigure(ctx); err != nil {
				return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
			}
			f.cleanupDeconfigured = true
		} else {
			// The attempt never proved or received a configured host: a failed
			// bootstrap can leave the pool-address registration live on a
			// half-configured host, where the configured-host prerequisite would
			// strand the cleanup. Withdraw without it and wait for the host's
			// Node to go -- by identity when the attempt tracked one, because a
			// Node that temporarily loses its address passes the address scan
			// while the object still exists, and only the address scan is
			// reserved for the no-identity case.
			if err := f.withdrawRegistrationSilent(ctx, f.address); err != nil {
				return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
			}
			if f.node != nil {
				if err := f.reset(ctx); err != nil {
					return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
				}
			} else if err := f.waitForNoHostNode(ctx, f.address); err != nil {
				return fmt.Errorf("cleanup unproved; selected host remains allocated: %w", err)
			}
			f.cleanupDeconfigured = true
		}
	}
	// When the case wires a direct host proof, it gates the release: the handoff
	// shape is only trustworthy after the host side was actually checked.
	if f.deconfiguredProof != nil && !f.deconfiguredProofPassed && !f.retainReservation {
		if err := f.deconfiguredProof(ctx); err != nil {
			f.retainReservation = true
			if markErr := f.markTeardown(ctx); markErr != nil {
				return errors.Join(fmt.Errorf("deconfiguration proof failed and the teardown marker could not be persisted; selected host remains allocated: %w", err), markErr)
			}
			return fmt.Errorf("deconfiguration proof failed; selected host remains reserved for Terraform teardown: %w", err)
		}
		f.deconfiguredProofPassed = true
	}
	if f.retainReservation {
		// The reservation is kept. When this attempt carries case-specific risk
		// state -- a wired direct proof or alias activity -- the refusal is also
		// persisted, because an unproven host must never reach a later constructor.
		// Plain retains keep the legacy same-job-adoptable behavior for the specs
		// that rely on flake retries.
		if f.deconfiguredProof != nil || len(f.registrationAliases) > 0 {
			if err := f.markTeardown(ctx); err != nil {
				return fmt.Errorf("teardown marker could not be persisted; selected host remains allocated: %w", err)
			}
		}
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
	pool, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedPool, metav1.GetOptions{})
	if err != nil {
		return err
	}
	poolOwner := pool.Annotations[lifecycleOwner]
	// A committed-but-unconfirmed pool release from this attempt: the update may
	// have landed while its response was lost, leaving the live pool in the
	// released shape (owner and teardown markers cleared, records, UID and DNS
	// alias intact) while the cached snapshot still carries them. Accepting the
	// exact released shape lets a repeated cleanup pass finish; the instances
	// side below accepts the same shape. A changed alias or a foreign marker
	// stays refused.
	poolReleased := poolReleasedShape(pool, f.pool)
	// The pool is verified first: its records are the whitelist the registration
	// check below relies on. The teardown marker and the recorded DNS alias are
	// part of the snapshot: a marker stamped or an alias changed after the last
	// confirmed state is foreign drift -- a foreign alias surviving the release
	// would send a later DNS attempt at the wrong host, and a release must
	// never clear or preserve either.
	if !poolReleased {
		if pool.UID != f.pool.UID || (poolOwner != f.owner && poolOwner != "") || !maps.Equal(pool.Data, f.pool.Data) ||
			pool.Annotations[lifecycleTeardown] != f.pool.Annotations[lifecycleTeardown] ||
			pool.Annotations[lifecycleDNSAlias] != f.pool.Annotations[lifecycleDNSAlias] {
			return fmt.Errorf("pool ownership or allocation changed during cleanup; refusing release")
		}
	}

	instances, err := f.core.ConfigMaps(winc.WMCONamespace).Get(ctx, suppliedInstances, metav1.GetOptions{})
	if err != nil {
		return err
	}
	instanceOwner := instances.Annotations[lifecycleOwner]
	// A committed-but-unconfirmed release from this attempt: the instances
	// update may have landed while its response was lost, leaving the live
	// ConfigMap in the released shape (owner and teardown markers cleared,
	// data and UID intact) while the cached snapshot still carries them.
	// Refusing that shape forever would strand the pool owner after a single
	// lost response; adopt it and finish the pool release instead. No foreign
	// writer clears these annotations -- a foreign lifecycle stamps its own
	// owner -- so the cleared shape with intact data is this attempt's own
	// committed release.
	instancesReleased := instances.UID == f.instances.UID &&
		maps.Equal(instances.Data, f.instances.Data) && instances.Data[f.address] == "" &&
		instanceOwner == "" && instances.Annotations[lifecycleTeardown] == ""
	// The teardown marker comparison mirrors the release confirmation below:
	// a concurrent or later-stamped marker means the reservation's cleanliness
	// was refuted after this snapshot, and clearing it would hand an unproven
	// host to the next attempt.
	if !instancesReleased {
		if instances.UID != f.instances.UID || (instanceOwner != f.owner && instanceOwner != "") ||
			!maps.Equal(instances.Data, f.instances.Data) || instances.Data[f.address] != "" ||
			instances.Annotations[lifecycleTeardown] != f.instances.Annotations[lifecycleTeardown] {
			return fmt.Errorf("instances ownership or registration changed during cleanup; refusing release")
		}
	}
	// No registration outside the supplied pool addresses may survive the release:
	// an untracked alias would hand the reservation to the next spec while WMCO
	// still holds the host registered.
	for registration := range instances.Data {
		if _, supplied := pool.Data[registration]; !supplied {
			return fmt.Errorf("instances carry unexplained registration %s; refusing release", registration)
		}
	}
	updatedInstances := instances
	if !instancesReleased && instanceOwner == f.owner {
		releasedInstances := instances.DeepCopy()
		delete(releasedInstances.Annotations, lifecycleOwner)
		delete(releasedInstances.Annotations, lifecycleTeardown)
		if len(releasedInstances.Annotations) == 0 {
			releasedInstances.Annotations = nil
		}
		updatedInstances, err = f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, releasedInstances, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		if updatedInstances.UID != instances.UID || !maps.Equal(updatedInstances.Data, instances.Data) ||
			updatedInstances.Annotations[lifecycleOwner] != "" || updatedInstances.Annotations[lifecycleTeardown] != "" {
			return fmt.Errorf("instances ownership release not confirmed")
		}
	}
	f.instances = updatedInstances

	updatedPool := pool
	if !poolReleased && poolOwner == f.owner {
		releasedPool := pool.DeepCopy()
		delete(releasedPool.Annotations, lifecycleOwner)
		delete(releasedPool.Annotations, lifecycleTeardown)
		if len(releasedPool.Annotations) == 0 {
			releasedPool.Annotations = nil
		}
		updatedPool, err = f.core.ConfigMaps(winc.WMCONamespace).Update(ctx, releasedPool, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		if updatedPool.UID != pool.UID || !maps.Equal(updatedPool.Data, pool.Data) ||
			updatedPool.Annotations[lifecycleOwner] != "" || updatedPool.Annotations[lifecycleTeardown] != "" {
			return fmt.Errorf("pool ownership release not confirmed")
		}
	}
	// The claim is discharged only with the confirmed release: a deferred
	// releaseUnmutatedClaim after this point is a no-op instead of an authority
	// failure against the already-cleared annotations.
	f.claimed = false
	f.pool = updatedPool
	return nil
}
