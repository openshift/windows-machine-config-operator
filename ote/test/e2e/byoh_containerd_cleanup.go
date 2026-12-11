package winc

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"
)

const (
	byohContainerdIDMSName  = "byoh-containerd-cleanup"
	byohContainerdSource    = "registry.example.test/byoh/containerd"
	byohContainerdMirror    = "mirror.example.test/byoh/containerd"
	byohContainerdCheckPath = `C:\k\containerd`
)

var byohIDMSGVR = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "imagedigestmirrorsets"}

// byohContainerdIDMS returns the synthetic ImageDigestMirrorSet used to prove that WMCO
// reconciles registry configuration onto a BYOH host while it is configured.
func byohContainerdIDMS() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "ImageDigestMirrorSet",
		"metadata": map[string]interface{}{
			"name": byohContainerdIDMSName,
		},
		"spec": map[string]interface{}{
			"imageDigestMirrors": []interface{}{
				map[string]interface{}{
					"source":  byohContainerdSource,
					"mirrors": []interface{}{byohContainerdMirror},
				},
			},
		},
	}}
}

// byohContainerdHostsTOMLPath returns the containerd registry configuration file WMCO
// writes for the synthetic source. WMCO keys the file by the registry hostname only, not
// the full source: pkg/registries truncates the source to its hostname before the
// fileShortPath is built, so the org path never appears in the directory name.
func byohContainerdHostsTOMLPath() string {
	sourceRegistry := strings.SplitN(byohContainerdSource, "/", 2)[0]
	return byohContainerdCheckPath + `\registries\` + sourceRegistry + `\hosts.toml`
}

// waitBYOHContainerdPath polls the selected host until its containerd directory matches
// the wanted state. The check uses the direct transport so it also works after the Node
// has been removed.
func waitBYOHContainerdPath(ctx context.Context, lifecycle *suppliedBYOHLifecycle, want bool) error {
	script := fmt.Sprintf(`if (Test-Path -LiteralPath '%s' -PathType Container) { 'True' } else { 'False' }`, byohContainerdCheckPath)
	wantString := "False"
	if want {
		wantString = "True"
	}
	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		output, err := lifecycle.checkHostDirect(ctx, script)
		if err != nil {
			e2e.Logf("BYOH containerd: direct path check failed: %v", err)
			return false, nil
		}
		return strings.TrimSpace(output) == wantString, nil
	})
	if err != nil {
		return fmt.Errorf("containerd path %s did not reach present=%t: %w", byohContainerdCheckPath, want, err)
	}
	return nil
}

// waitBYOHContainerdMirror polls the selected host until WMCO has written the synthetic
// mirror into the containerd registry configuration. Both the file and its mirror entry
// are hostname-scoped: pkg/registries truncates the source before the file path is built
// and truncates the mirror before the [host."https://<mirror>/v2"] entry is generated,
// so the org path never appears in either.
func waitBYOHContainerdMirror(ctx context.Context, lifecycle *suppliedBYOHLifecycle) error {
	path := byohContainerdHostsTOMLPath()
	script := fmt.Sprintf(`if (Test-Path -LiteralPath '%s' -PathType Leaf) { Get-Content -LiteralPath '%s' -Raw }`, path, path)
	mirrorRegistry := strings.SplitN(byohContainerdMirror, "/", 2)[0]
	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		output, err := lifecycle.checkHostDirect(ctx, script)
		if err != nil {
			e2e.Logf("BYOH containerd: mirror check failed: %v", err)
			return false, nil
		}
		return strings.Contains(output, mirrorRegistry), nil
	})
	if err != nil {
		return fmt.Errorf("containerd registry config did not include %s: %w", byohContainerdMirror, err)
	}
	return nil
}
