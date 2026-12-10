package winc

import (
	"context"
	"fmt"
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
)

const (
	sshRelayImage = "registry.k8s.io/e2e-test-images/busybox:1.29-2"
	// The relay copies the mounted private key to this path on the relay node before
	// chrooting; /tmp on a disposable CI node is acceptable for the key's short stay.
	sshRelayKeyPath     = "/tmp/byoh-ssh-relay.key"
	sshRelayWaitTimeout = 3 * time.Minute
)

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
	relayNode, err := sshRelayNode(ctx, f.core.Nodes())
	if err != nil {
		return "", err
	}
	podName := "byoh-ssh-relay-" + strings.ToLower(string(uuid.NewUUID()))
	pod := newSSHRelayPod(podName, relayNode, f.username, f.address, encodePowerShellScript(script))
	pods := f.core.Pods(wmcoNamespace)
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
	list, err := nodes.List(ctx, metav1.ListOptions{LabelSelector: linuxNodeLabel})
	if err != nil {
		return "", fmt.Errorf("list linux nodes for the ssh relay: %w", err)
	}
	candidates := make([]string, 0, len(list.Items))
	for _, node := range list.Items {
		// Kubernetes role labels conventionally carry an empty value, so presence is
		// what identifies a worker, not a non-empty one.
		if _, ok := node.Labels[workerRoleLabel]; !ok {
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
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: wmcoNamespace,
			Labels:    map[string]string{"run": podName},
		},
		Spec: corev1.PodSpec{
			NodeName:                     nodeName,
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &noToken,
			Containers: []corev1.Container{{
				Name:    podName,
				Image:   sshRelayImage,
				Command: []string{"/bin/sh", "-c", sshRelayCommand(username, address, encodedScript)},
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
						Secret: &corev1.SecretVolumeSource{SecretName: privateKeySecret},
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
func sshRelayCommand(username, address, encodedScript string) string {
	key := strings.TrimPrefix(sshRelayKeyPath, "/")
	stdout := key + ".out"
	stderr := key + ".err"
	return strings.Join([]string{
		"rm -f /host/" + key + " /host/" + stdout + " /host/" + stderr,
		fmt.Sprintf("cp /key/%s /host/%s", privateKeySecretKey, key),
		fmt.Sprintf("chmod 600 /host/%s", key),
		fmt.Sprintf("chroot /host /usr/bin/ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=30 -o BatchMode=yes -i %s %s@%s powershell -NoProfile -EncodedCommand %s > /host/%s 2> /host/%s",
			sshRelayKeyPath, username, address, encodedScript, stdout, stderr),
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
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, sshRelayWaitTimeout, true, func(ctx context.Context) (bool, error) {
		current, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, fmt.Errorf("ssh relay pod %s disappeared: %w", name, err)
			}
			return false, nil
		}
		if string(current.UID) != uid {
			return false, fmt.Errorf("ssh relay pod %s was replaced: expected UID %s, got %s", name, uid, current.UID)
		}
		phase = current.Status.Phase
		return phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
	})
	if err != nil {
		return phase, fmt.Errorf("ssh relay pod %s did not complete within %s: %w", name, sshRelayWaitTimeout, err)
	}
	return phase, nil
}
