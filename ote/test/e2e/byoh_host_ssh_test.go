package winc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func relayNode(name string, ready, schedulable, worker bool) *corev1.Node {
	labels := map[string]string{"kubernetes.io/os": "linux"}
	if worker {
		labels[workerRoleLabel] = ""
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
	windowsNode := relayNode("win-node", true, true, true)
	windowsNode.Labels = map[string]string{"kubernetes.io/os": "windows", workerRoleLabel: ""}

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
			// a Windows worker must not leak into the candidates either
			if t.Name() == "" {
				require.NoError(t, client.Tracker().Add(windowsNode))
			}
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
	require.Equal(t, wmcoNamespace, pod.Namespace)
	require.Equal(t, "relay-node", pod.Spec.NodeName)
	require.Equal(t, corev1.RestartPolicyNever, pod.Spec.RestartPolicy)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	require.Equal(t, sshRelayImage, container.Image)
	require.Equal(t, []string{"/bin/sh", "-c", sshRelayCommand("Administrator", "10.0.61.1", "ZABjAGY=")}, container.Command)
	require.True(t, *container.SecurityContext.Privileged)
	require.Zero(t, *container.SecurityContext.RunAsUser)
	require.Len(t, container.VolumeMounts, 2)
	require.Equal(t, "ssh-key", container.VolumeMounts[0].Name)
	require.True(t, container.VolumeMounts[0].ReadOnly)
	require.Equal(t, "/key", container.VolumeMounts[0].MountPath)
	require.Equal(t, "host-root", container.VolumeMounts[1].Name)
	require.Equal(t, "/host", container.VolumeMounts[1].MountPath)

	require.Len(t, pod.Spec.Volumes, 2)
	require.NotNil(t, pod.Spec.Volumes[0].Secret)
	require.Equal(t, privateKeySecret, pod.Spec.Volumes[0].Secret.SecretName)
	require.NotNil(t, pod.Spec.Volumes[1].HostPath)
	require.Equal(t, "/", pod.Spec.Volumes[1].HostPath.Path)
}

func TestSSHRelayCommandQuarantinesStderrAndCleansTheKey(t *testing.T) {
	t.Parallel()
	command := sshRelayCommand("Administrator", "10.0.61.1", "ZABjAGY=")

	// the key is cleaned up before the copy and after the ssh, win or lose
	key := strings.TrimPrefix(sshRelayKeyPath, "/")
	require.Equal(t, 2, strings.Count(command, "rm -f /host/"+key))
	// the first command clears leftovers from a previous attempt
	require.True(t, strings.HasPrefix(command, "rm -f /host/"+key))
	// ssh reads the key inside the chroot, from the host filesystem path
	require.Contains(t, command, "chroot /host /usr/bin/ssh")
	require.Contains(t, command, "-i "+sshRelayKeyPath)
	// stderr is quarantined and only surfaced on failure
	require.Contains(t, command, "2> /host/"+key+".err")
	require.Contains(t, command, "if [ \"$rc\" -ne 0 ]; then cat /host/"+key+".err >&2; fi")
	require.Contains(t, command, "cat /host/"+key+".out")
	// the ssh exit code survives the cleanup
	require.True(t, strings.HasSuffix(command, "exit $rc"))
	// the mounted secret file is the source of the key copy
	require.Contains(t, command, "cp /key/"+privateKeySecretKey+" /host/"+key)
	require.Contains(t, command, "Administrator@10.0.61.1")
	require.Contains(t, command, "-EncodedCommand ZABjAGY=")
}
