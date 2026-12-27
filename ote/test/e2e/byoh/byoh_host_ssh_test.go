package byoh

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

func relayNode(name string, ready, schedulable, worker bool) *corev1.Node {
	labels := map[string]string{"kubernetes.io/os": "linux"}
	if worker {
		labels[winc.WorkerRoleLabel] = ""
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Unschedulable: !schedulable},
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	return node
}

func TestSSHRelayNodeRequiresReadySchedulableWorker(t *testing.T) {
	t.Parallel()
	// A Ready schedulable Windows worker is deliberately part of every case. The
	// relay must never run on a Windows node, and the no-candidate case fails if
	// the os=linux exclusion regresses because this node would then be chosen.
	windowsNode := relayNode("win-node", true, true, true)
	windowsNode.Labels = map[string]string{"kubernetes.io/os": "windows", winc.WorkerRoleLabel: ""}

	for _, tc := range []struct {
		name    string
		nodes   []*corev1.Node
		want    string
		wantErr string
	}{{
		name:    "picks the first sorted ready schedulable worker",
		nodes:   []*corev1.Node{relayNode("b-node", true, true, true), relayNode("a-node", true, true, true), relayNode("c-node", true, true, true)},
		want:    "a-node",
		wantErr: "",
	}, {
		name:    "skips control plane, cordoned and not ready nodes",
		nodes:   []*corev1.Node{relayNode("cp-node", true, true, false), relayNode("cordoned", true, false, true), relayNode("notready", false, true, true), relayNode("good", true, true, true)},
		want:    "good",
		wantErr: "",
	}, {
		name:    "no candidate returns an error",
		nodes:   []*corev1.Node{relayNode("cp-node", true, true, false), relayNode("notready", false, true, true)},
		want:    "",
		wantErr: "no Ready schedulable Linux worker node available for the ssh relay",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, node := range tc.nodes {
				require.NoError(t, client.Tracker().Add(node))
			}
			// The Windows worker must never leak into the candidates in any case.
			require.NoError(t, client.Tracker().Add(windowsNode))
			got, err := sshRelayNode(context.Background(), client.CoreV1().Nodes())
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNewSSHRelayPodSpec(t *testing.T) {
	t.Parallel()
	pod := newSSHRelayPod("byoh-ssh-relay-1", "relay-node", "Administrator", "10.0.61.1", "ZABjAGY=")
	require.Equal(t, "byoh-ssh-relay-1", pod.Name)
	require.Equal(t, winc.WMCONamespace, pod.Namespace)
	require.Equal(t, "relay-node", pod.Spec.NodeName)
	require.Equal(t, corev1.RestartPolicyNever, pod.Spec.RestartPolicy)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	require.Equal(t, sshRelayImage, container.Image)
	require.Equal(t, []string{"/bin/sh", "-c", sshRelayCommand("Administrator", "10.0.61.1", "ZABjAGY=", relayKeyPath("byoh-ssh-relay-1"))}, container.Command)
	require.True(t, *container.SecurityContext.Privileged)
	require.Zero(t, *container.SecurityContext.RunAsUser)
	require.Len(t, container.VolumeMounts, 2)
	require.Equal(t, "ssh-key", container.VolumeMounts[0].Name)
	require.True(t, container.VolumeMounts[0].ReadOnly)
	require.Equal(t, "/key", container.VolumeMounts[0].MountPath)
	require.Equal(t, "host-root", container.VolumeMounts[1].Name)
	require.Equal(t, "/host", container.VolumeMounts[1].MountPath)
	// The preStop hook is the guarantee the key leaves the node when the pod is
	// deleted mid-run: sentinel first, then removal of the key and capture files.
	require.NotNil(t, container.Lifecycle)
	require.NotNil(t, container.Lifecycle.PreStop)
	require.NotNil(t, container.Lifecycle.PreStop.Exec)
	hook := strings.Join(container.Lifecycle.PreStop.Exec.Command, " ")
	require.Contains(t, hook, "touch /tmp/relay-stopping")
	// the hook removes this relay's own files only: the key path carries the pod name
	require.Contains(t, hook, "rm -f /host/tmp/byoh-ssh-relay-1.key")
	require.Contains(t, hook, "/host/tmp/byoh-ssh-relay-1.key.out")
	require.Contains(t, hook, "/host/tmp/byoh-ssh-relay-1.key.err")

	require.Len(t, pod.Spec.Volumes, 2)
	require.NotNil(t, pod.Spec.Volumes[0].Secret)
	require.Equal(t, privateKeySecret, pod.Spec.Volumes[0].Secret.SecretName)
	// the mounted key file is never world-readable on the relay node
	require.NotNil(t, pod.Spec.Volumes[0].Secret.DefaultMode)
	require.Equal(t, int32(0o600), *pod.Spec.Volumes[0].Secret.DefaultMode)
	require.NotNil(t, pod.Spec.Volumes[1].HostPath)
	require.Equal(t, "/", pod.Spec.Volumes[1].HostPath.Path)
}

func TestSSHRelayCommandQuarantinesStderrAndCleansTheKey(t *testing.T) {
	t.Parallel()
	keyPath := relayKeyPath("byoh-ssh-relay-test")
	command := sshRelayCommand("Administrator", "10.0.61.1", "ZABjAGY=", keyPath)

	key := strings.TrimPrefix(keyPath, "/")
	// the key is removed before the copy, when the copy itself fails, once more
	// right after the copy when the preStop hook already stopped the relay, and
	// after the ssh, win or lose
	require.Equal(t, 4, strings.Count(command, "rm -f /host/"+key))
	// a relay deleted before the command touched the key exits instead of copying
	// the key after the hook cleanup ran
	require.True(t, strings.HasPrefix(command, "if [ -f /tmp/relay-stopping ]; then exit 0; fi"))
	// the copy is wrapped: a hook firing mid-copy cannot leave the key behind,
	// the guard right after the copy removes whatever landed and exits
	require.Contains(t, command, "if [ -f /tmp/relay-stopping ]; then rm -f /host/"+key+" ")
	// ssh reads the key inside the chroot, from the relay's own host filesystem path
	require.Contains(t, command, "chroot /host /usr/bin/ssh")
	require.Contains(t, command, "-i "+keyPath)
	// the copy is private from creation: the umask clears group and world bits, and
	// a failed copy stops the relay instead of continuing without a usable key
	require.Contains(t, command, "umask 077")
	require.Contains(t, command, "exit 9; }")
	// stderr is quarantined and only surfaced on failure
	require.Contains(t, command, "2> /host/"+key+".err")
	require.Contains(t, command, "if [ \"$rc\" -ne 0 ]; then cat /host/"+key+".err >&2; fi")
	require.Contains(t, command, "cat /host/"+key+".out")
	// the ssh exit code survives the cleanup
	require.True(t, strings.HasSuffix(command, "exit $rc"))
	// the mounted secret file is the source of the key copy
	require.Contains(t, command, "cp /key/"+privateKeySecretKey+" /host/"+key)
	require.Contains(t, command, `'Administrator'@'10.0.61.1'`)
	require.Contains(t, command, "-EncodedCommand ZABjAGY=")
}

func TestCheckHostDirectValidatesCredentials(t *testing.T) {
	t.Parallel()
	f, _ := lifecycleFixture(t)
	// An empty cluster keeps the valid-credential case from ever creating a relay
	// pod: with no node candidates the call must fail at selection, not validation.
	f.core = fake.NewSimpleClientset().CoreV1()

	// ssh would parse a leading dash as an option rather than the user@host target
	f.username = "-oProxyCommand=evil"
	f.address = "10.0.61.1"
	_, err := f.checkHostDirect(context.Background(), "ZABjAGY=")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rejects unsafe username")

	// the same injection through the address
	f.username = "Administrator"
	f.address = "-oProxyCommand=evil"
	_, err = f.checkHostDirect(context.Background(), "ZABjAGY=")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rejects unsafe username")

	// an embedded separator would re-split the user@host argument
	f.address = "10.0.61.1@evil"
	_, err = f.checkHostDirect(context.Background(), "ZABjAGY=")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rejects unsafe username")

	// valid credentials pass validation and fail later at relay node selection
	f.address = "10.0.61.1"
	_, err = f.checkHostDirect(context.Background(), "ZABjAGY=")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "rejects unsafe")
	require.Contains(t, err.Error(), "no Ready schedulable Linux worker")
}

func TestWaitSSHRelayCompletionPreservesReadErrors(t *testing.T) {
	t.Parallel()
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("pod reads are denied")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_, err := waitSSHRelayCompletion(ctx, client.CoreV1().Pods(metav1.NamespaceDefault), "byoh-ssh-relay-x", "uid-1")
	require.Error(t, err)
	// a persistent read failure must stay diagnosable in the completion error
	require.Contains(t, err.Error(), "did not complete within")
	require.Contains(t, err.Error(), "last pod read error")
	require.Contains(t, err.Error(), "pod reads are denied")
}
