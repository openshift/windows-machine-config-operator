package byoh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf16"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

const lifecycleConfiguredCommand = `$ProgressPreference='SilentlyContinue';
$names=@('kubelet','containerd','windows-instance-config-daemon');
foreach($n in $names){$svc=Get-Service -Name $n -ErrorAction SilentlyContinue;if($null -eq $svc -or $svc.Status -ne 'Running'){Write-Output 'BYOH_SERVICES_NOT_RUNNING';exit 1}};
foreach($p in @('C:\k\cni','C:\k\containerd')){if(!(Test-Path -LiteralPath $p -PathType Container)){Write-Output 'BYOH_PATH_MISSING';exit 1}};
Write-Output 'BYOH_OK'`

type hostProcessOutputWait struct {
	output    []byte
	attempts  int
	lastError error
}

func waitForHostProcessOutput(ctx context.Context, getLogs winc.HostProcessLogGetter, markers ...string) (hostProcessOutputWait, error) {
	result := hostProcessOutputWait{}
	err := wait.PollUntilContextTimeout(ctx, time.Second, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		result.attempts++
		out, err := getLogs(ctx)
		if err != nil {
			result.lastError = err
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if winc.IsTransientHostProcessAPIError(err) {
				return false, nil
			}
			return false, err
		}
		result.output = out
		for _, marker := range markers {
			if !bytes.Contains(result.output, []byte(marker)) {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		statuses := make([]string, len(markers))
		for i, marker := range markers {
			statuses[i] = fmt.Sprintf("%s=%t", marker, bytes.Contains(result.output, []byte(marker)))
		}
		lastError := "none"
		if result.lastError != nil {
			lastError = winc.SafeKubernetesAPIError(result.lastError)
		}
		return result, fmt.Errorf(
			"HostProcess output incomplete after timeout: markers=[%s] attempts=%d bytes=%d lastError=%s: %w",
			strings.Join(statuses, ","), result.attempts, len(result.output), lastError, err)
	}
	return result, nil
}

func encodePowerShellScript(script string) string {
	encoded := utf16.Encode([]rune(script))
	data := make([]byte, len(encoded)*2)
	for i, value := range encoded {
		data[2*i], data[2*i+1] = byte(value), byte(value>>8)
	}
	return base64.StdEncoding.EncodeToString(data)
}

func hostProcessCommandFingerprint(command []string) string {
	digest := sha256.Sum256([]byte(strings.Join(command, "\x00")))
	return fmt.Sprintf("%x", digest)
}

func hostProcessControlPodMatches(current, wanted *corev1.Pod) bool {
	if current == nil || wanted == nil || current.UID == "" || current.Name != wanted.Name || current.Namespace != wanted.Namespace ||
		len(current.Spec.Containers) != 1 || len(wanted.Spec.Containers) != 1 {
		return false
	}
	container := current.Spec.Containers[0]
	wantedContainer := wanted.Spec.Containers[0]
	return current.Spec.NodeName == wanted.Spec.NodeName && current.Spec.HostNetwork &&
		container.Name == wantedContainer.Name && container.Image == wantedContainer.Image &&
		reflect.DeepEqual(container.Command, wantedContainer.Command) &&
		current.Spec.OS != nil && current.Spec.OS.Name == corev1.Windows
}

func reconcileAmbiguousHostProcessPod(ctx context.Context, pods corev1client.PodInterface, pod *corev1.Pod) (*corev1.Pod, error) {
	var found *corev1.Pod
	err := wait.PollUntilContextTimeout(ctx, time.Second, winc.HostProcessPodGetTimeout, true, func(ctx context.Context) (bool, error) {
		requestCtx, cancel := context.WithTimeout(ctx, winc.HostProcessPodGetTimeout)
		current, err := pods.Get(requestCtx, pod.Name, metav1.GetOptions{})
		cancel()
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			if apierrors.IsNotFound(err) || winc.IsTransientHostProcessAPIError(err) {
				return false, nil
			}
			return false, err
		}
		if !hostProcessControlPodMatches(current, pod) {
			return false, fmt.Errorf("HostProcess pod read-back admitted specification changed")
		}
		found = current
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

func runHostProcessControl(ctx context.Context, pods corev1client.PodInterface, nodeName string, command []string, timeout time.Duration, markers ...string) (retErr error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pod := winc.NewHostProcessCommandPod("byoh-control-"+string(uuid.NewUUID()), nodeName, winc.WindowsDebugImage, command)
	pod.Spec.NodeName, pod.Spec.NodeSelector = nodeName, nil
	noToken := false
	pod.Spec.AutomountServiceAccountToken = &noToken
	created, err := winc.CreateHostProcessPod(probeCtx, pod, func(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
		return pods.Create(ctx, pod, metav1.CreateOptions{})
	})
	if err != nil && (created == nil || created.UID == "") {
		reconciled, reconcileErr := reconcileAmbiguousHostProcessPod(probeCtx, pods, pod)
		if reconcileErr != nil {
			return errors.Join(
				fmt.Errorf("HostProcess control pod creation failed: %w", err),
				fmt.Errorf("HostProcess control ambiguous pod read-back failed: %w", reconcileErr))
		}
		created = reconciled
	}
	if created != nil && created.UID != "" {
		defer func() {
			if err := winc.CleanupHostProcessPod(pod.Name, created.UID, pods.Delete); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("HostProcess control cleanup failed: %w", err))
			}
		}()
	}
	if err != nil {
		return fmt.Errorf("HostProcess control pod creation failed: %w", err)
	}
	get := func(ctx context.Context) (*corev1.Pod, error) {
		current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if current.UID != created.UID || current.Spec.NodeName != nodeName || !current.Spec.HostNetwork || len(current.Spec.Containers) != 1 || current.Spec.Containers[0].Image != winc.WindowsDebugImage || !reflect.DeepEqual(current.Spec.Containers[0].Command, command) {
			return nil, fmt.Errorf("HostProcess control admitted specification changed")
		}
		return current, nil
	}
	state := &winc.HostProcessPodState{}
	phase, err := winc.WaitForHostProcessPodCompletion(probeCtx, pod.Name, created.UID, get, state, nil, nil, winc.DefaultHostProcessCompletionConfig())
	if err != nil {
		return fmt.Errorf("HostProcess control completion failed: pod=%s: %w", state.Summary(time.Now(), created.UID), err)
	}
	if phase != corev1.PodSucceeded {
		current, getErr := get(probeCtx)
		if getErr != nil {
			return fmt.Errorf("HostProcess control failed with phase=%s; snapshot unavailable: %w", phase, getErr)
		}
		snapshot := winc.NewHostProcessPodSnapshot(current, time.Now())
		return fmt.Errorf("HostProcess control failed with phase=%s: pod={%s}", phase, winc.FormatHostProcessPodSnapshotFields(snapshot))
	}
	getLogs := func(ctx context.Context) ([]byte, error) {
		return winc.GetHostProcessLogsForUID(ctx, pod.Name, created.UID, get, func(ctx context.Context) ([]byte, error) {
			return pods.GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
		})
	}
	output, err := winc.RetrieveHostProcessLogs(probeCtx, getLogs, winc.DefaultHostProcessLogRetryConfig())
	if err != nil {
		return fmt.Errorf("HostProcess control log retrieval failed: %w", err)
	}
	missing := false
	for _, marker := range markers {
		if !bytes.Contains(output, []byte(marker)) {
			missing = true
			break
		}
	}
	if missing {
		waitResult, waitErr := waitForHostProcessOutput(probeCtx, getLogs, markers...)
		if waitErr != nil {
			current, getErr := get(probeCtx)
			if getErr != nil {
				return fmt.Errorf("HostProcess control failed; snapshot unavailable: %w", errors.Join(waitErr, getErr))
			}
			snapshot := winc.NewHostProcessPodSnapshot(current, time.Now())
			return fmt.Errorf(
				"HostProcess control failed: commandSHA256=%s commandBytes=%d pod={%s}: %w",
				hostProcessCommandFingerprint(command),
				len(strings.Join(command, "\x00")),
				winc.FormatHostProcessPodSnapshotFields(snapshot), waitErr)
		}
		output = waitResult.output
	}
	if len(output) > 4096 {
		return fmt.Errorf("HostProcess control output exceeds 4096 bytes")
	}
	return nil
}

func (f *suppliedBYOHLifecycle) checkHostProcess(ctx context.Context, command string) (string, error) {
	if f.node == nil {
		return "", fmt.Errorf("cannot run HostProcess command without a Node")
	}
	marker := "BYOH_OK"
	encoded := []string{"powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShellScript(command)}
	timeout := 2 * time.Minute
	if err := runHostProcessControl(ctx, f.core.Pods(winc.WMCONamespace), f.node.Name, encoded, timeout, marker); err != nil {
		return "", err
	}
	return marker, nil
}
