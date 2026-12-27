package byoh

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

const (
	sshRelayImage       = "registry.k8s.io/e2e-test-images/busybox:1.29-2"
	sshRelayWaitTimeout = 3 * time.Minute
)

// relayUsernamePattern allows the plain Windows local account forms the pool uses;
// relayAddressPattern allows IPv4, IPv6 (including a zone suffix) and DNS names.
// Both require an alphanumeric first character, so ssh can never mistake either
// value for an option (-oProxyCommand=...) or re-split the user@host target on an
// embedded '@'. Anything outside these allow-lists is rejected before a relay pod
// is created.
var (
	relayUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	relayAddressPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:%-]{0,253}$`)
)

// relayKeyPath is the host-filesystem path of one relay's private key, derived from
// the relay pod's name. checkHostDirect does not wait for a deleted relay to finish
// terminating, so a late preStop hook on the same node must never be able to remove
// a newer relay's key: every relay creates and removes only its own files. /tmp on
// a disposable CI node is acceptable for the key's short stay.
func relayKeyPath(podName string) string {
	return "/tmp/" + podName + ".key"
}

// checkHostDirect runs a PowerShell script against the supplied host through an ssh relay
// pod bound to a Linux worker node. Unlike checkHostProcess it does not need a Node object,
// so it also works after WMCO deconfiguration has removed the Node. The suite itself runs
// outside the cluster network and cannot route to the BYOH VPC, so the ssh connection must
// originate inside the cluster: the relay mounts the cloud-private-key secret, copies the
// key onto the relay node's filesystem and runs the node's own openssh client against the
// host. The key never appears in the pod spec. A failed ssh exits non-zero, so the pod
// phase distinguishes a host answer from a transport failure and the pod log carries the
// ssh diagnostics either way.
func (f *suppliedBYOHLifecycle) checkHostDirect(ctx context.Context, script string) (string, error) {
	if f.address == "" || f.username == "" {
		return "", fmt.Errorf("direct host transport requires an address and username")
	}
	// ssh would parse a leading dash as an option and would move the user@host
	// split on an embedded separator, so both values must pass their allow-list
	// before the relay pod is created; anything unexpected is rejected outright.
	if !relayUsernamePattern.MatchString(f.username) || !relayAddressPattern.MatchString(f.address) {
		return "", fmt.Errorf("direct host transport rejects unsafe username %q or address %q", f.username, f.address)
	}
	relayNode, err := sshRelayNode(ctx, f.core.Nodes())
	if err != nil {
		return "", err
	}
	podName := "byoh-ssh-relay-" + strings.ToLower(string(uuid.NewUUID()))
	pod := newSSHRelayPod(podName, relayNode, f.username, f.address, encodePowerShellScript(script))
	pods := f.core.Pods(winc.WMCONamespace)
	created, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("create ssh relay pod %s on %s: %w", podName, relayNode, err)
	}
	defer func() {
		deleteCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		preconditions := metav1.Preconditions{UID: &created.UID}
		if err := pods.Delete(deleteCtx, podName, metav1.DeleteOptions{Preconditions: &preconditions}); err != nil && !apierrors.IsNotFound(err) {
			e2e.Logf("BYOH containerd: failed to delete ssh relay pod %s: %v", podName, err)
		}
	}()
	phase, err := waitSSHRelayCompletion(ctx, pods, podName, string(created.UID))
	if err != nil {
		return "", err
	}
	logs, err := pods.GetLogs(podName, &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		return "", fmt.Errorf("read ssh relay pod %s logs: %w", podName, err)
	}
	if phase != corev1.PodSucceeded {
		return string(logs), fmt.Errorf("ssh relay %s to host %s failed: %s", podName, f.address, strings.TrimSpace(string(logs)))
	}
	return strings.TrimSpace(string(logs)), nil
}

// sshRelayNode picks a Ready, schedulable Linux worker node to originate the ssh
// connection from. The list is sorted so the choice is deterministic.
func sshRelayNode(ctx context.Context, nodes corev1client.NodeInterface) (string, error) {
	list, err := nodes.List(ctx, metav1.ListOptions{LabelSelector: winc.LinuxNodeLabel})
	if err != nil {
		return "", fmt.Errorf("list linux nodes for the ssh relay: %w", err)
	}
	// The label selector is the primary filter on a real cluster, but it is enforced
	// again on the returned items: a Windows node must never run the relay, and the
	// unit tests can only prove that exclusion through this check because the fake
	// client ignores selectors.
	linuxOSLabel, linuxOSValue, _ := strings.Cut(winc.LinuxNodeLabel, "=")
	candidates := make([]string, 0, len(list.Items))
	for _, node := range list.Items {
		if node.Labels[linuxOSLabel] != linuxOSValue {
			continue
		}
		// Kubernetes role labels conventionally carry an empty value, so presence is
		// what identifies a worker, not a non-empty one.
		if _, ok := node.Labels[winc.WorkerRoleLabel]; !ok {
			continue
		}
		if node.Spec.Unschedulable {
			continue
		}
		if !nodeReady(node) {
			continue
		}
		candidates = append(candidates, node.Name)
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no Ready schedulable Linux worker node available for the ssh relay")
	}
	sort.Strings(candidates)
	return candidates[0], nil
}

func nodeReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// newSSHRelayPod builds the one-shot relay pod. It binds to the node directly, like the
// HostProcess control pods, so scheduling cannot move the relay.
func newSSHRelayPod(podName, nodeName, username, address, encodedScript string) *corev1.Pod {
	privileged := true
	runAsRoot := int64(0)
	noToken := false
	secretKeyMode := int32(0o600)
	key := strings.TrimPrefix(relayKeyPath(podName), "/")
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: winc.WMCONamespace,
			Labels:    map[string]string{"run": podName},
		},
		Spec: corev1.PodSpec{
			NodeName:                     nodeName,
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &noToken,
			Containers: []corev1.Container{{
				Name:    podName,
				Image:   sshRelayImage,
				Command: []string{"/bin/sh", "-c", sshRelayCommand(username, address, encodedScript, relayKeyPath(podName))},
				// The in-command key removal never runs when the pod is deleted mid-run
				// (/bin/sh is PID 1 and has no signal handling). The preStop hook is
				// the guarantee that the copied key leaves the relay node: it stamps a
				// sentinel first, so the in-band command stops before it can re-copy
				// the key after cleanup, then removes the key and the capture files.
				Lifecycle: &corev1.Lifecycle{
					PreStop: &corev1.LifecycleHandler{
						Exec: &corev1.ExecAction{
							Command: []string{"/bin/sh", "-c", strings.Join([]string{
								"touch /tmp/relay-stopping",
								fmt.Sprintf("rm -f /host/%s /host/%s.out /host/%s.err", key, key, key),
							}, "; ")},
						},
					},
				},
				SecurityContext: &corev1.SecurityContext{
					Privileged: &privileged,
					RunAsUser:  &runAsRoot,
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "ssh-key", MountPath: "/key", ReadOnly: true},
					{Name: "host-root", MountPath: "/host"},
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: "ssh-key",
					VolumeSource: corev1.VolumeSource{
						// The mounted key is readable by the container only: the volume
						// default of 0644 would expose the key to every local reader.
						Secret: &corev1.SecretVolumeSource{SecretName: privateKeySecret, DefaultMode: &secretKeyMode},
					},
				},
				{
					Name: "host-root",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{Path: "/"},
					},
				},
			},
		},
	}
}

// sshRelayCommand copies the mounted private key onto the relay node's host filesystem,
// runs the node's openssh client inside a chroot to reach the BYOH host, and removes the
// key again regardless of the ssh outcome. The ssh exit code becomes the container exit
// code without `set -e`, so a failing ssh cannot skip the key cleanup. ssh stderr is
// quarantined: on success only the host's stdout is emitted, so small answers stay
// comparable; on failure the stderr file is printed for diagnostics.
// shellQuote wraps a value in single quotes so it passes through the relay's
// sh -c unchanged; embedded single quotes use the '"'"' form.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func sshRelayCommand(username, address, encodedScript, keyPath string) string {
	key := strings.TrimPrefix(keyPath, "/")
	stdout := key + ".out"
	stderr := key + ".err"
	return strings.Join([]string{
		// The preStop hook stamps /tmp/relay-stopping before its cleanup: stop before
		// touching the key so the hook cannot race a re-copy.
		"if [ -f /tmp/relay-stopping ]; then exit 0; fi",
		fmt.Sprintf("rm -f /host/%s /host/%s /host/%s", key, stdout, stderr),
		// The copy is private from the moment it is created: the umask removes group
		// and world bits before cp applies the source mode, and a failed copy stops
		// the relay instead of continuing without a usable key.
		"umask 077",
		fmt.Sprintf("cp /key/%s /host/%s || { rm -f /host/%s /host/%s /host/%s; exit 9; }",
			privateKeySecretKey, key, key, stdout, stderr),
		// The hook can fire while the copy runs: drop whatever landed and stop, so
		// the key cannot exist on the host after the hook cleanup ran.
		fmt.Sprintf("if [ -f /tmp/relay-stopping ]; then rm -f /host/%s /host/%s /host/%s; exit 0; fi", key, stdout, stderr),
		fmt.Sprintf("chmod 600 /host/%s", key),
		fmt.Sprintf("chroot /host /usr/bin/ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=30 -o BatchMode=yes -i %s %s@%s powershell -NoProfile -EncodedCommand %s > /host/%s 2> /host/%s",
			keyPath, shellQuote(username), shellQuote(address), encodedScript, stdout, stderr),
		"rc=$?",
		fmt.Sprintf("if [ \"$rc\" -ne 0 ]; then cat /host/%s >&2; fi", stderr),
		fmt.Sprintf("cat /host/%s", stdout),
		fmt.Sprintf("rm -f /host/%s /host/%s /host/%s", key, stdout, stderr),
		"exit $rc",
	}, "; ")
}

// waitSSHRelayCompletion polls the relay pod until it leaves the Running/Pending phases.
func waitSSHRelayCompletion(ctx context.Context, pods corev1client.PodInterface, name, uid string) (corev1.PodPhase, error) {
	var phase corev1.PodPhase
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, sshRelayWaitTimeout, true, func(ctx context.Context) (bool, error) {
		current, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, fmt.Errorf("ssh relay pod %s disappeared: %w", name, err)
			}
			// Transient errors keep being retried, but the last one is preserved so
			// a persistent failure stays diagnosable in the completion error.
			lastErr = err
			return false, nil
		}
		if string(current.UID) != uid {
			return false, fmt.Errorf("ssh relay pod %s was replaced: expected UID %s, got %s", name, uid, current.UID)
		}
		phase = current.Status.Phase
		return phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
	})
	if err != nil {
		if lastErr != nil {
			return phase, fmt.Errorf("ssh relay pod %s did not complete within %s: %w; last pod read error: %w",
				name, sshRelayWaitTimeout, err, lastErr)
		}
		return phase, fmt.Errorf("ssh relay pod %s did not complete within %s: %w", name, sshRelayWaitTimeout, err)
	}
	return phase, nil
}
