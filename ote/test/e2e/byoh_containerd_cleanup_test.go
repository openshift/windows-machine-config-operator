package winc

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestBYOHContainerdHostsTOMLPath(t *testing.T) {
	want := `C:\k\containerd\registries\registry.example.test\hosts.toml`
	if got := byohContainerdHostsTOMLPath(); got != want {
		t.Fatalf("path=%q, want %q", got, want)
	}
}

func TestBYOHContainerdIDMS(t *testing.T) {
	obj := byohContainerdIDMS()
	if obj.GetAPIVersion() != "config.openshift.io/v1" || obj.GetKind() != "ImageDigestMirrorSet" || obj.GetName() != byohContainerdIDMSName {
		t.Fatalf("unexpected object identity: %s %s %s", obj.GetAPIVersion(), obj.GetKind(), obj.GetName())
	}
	mirrors, found, err := unstructured.NestedSlice(obj.Object, "spec", "imageDigestMirrors")
	if err != nil || !found || len(mirrors) != 1 {
		t.Fatalf("imageDigestMirrors: found=%t len=%d err=%v", found, len(mirrors), err)
	}
	entry, ok := mirrors[0].(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected mirror entry type %T", mirrors[0])
	}
	if entry["source"] != byohContainerdSource {
		t.Fatalf("source=%v, want %s", entry["source"], byohContainerdSource)
	}
	gotMirrors, ok := entry["mirrors"].([]interface{})
	if !ok || len(gotMirrors) != 1 || gotMirrors[0] != byohContainerdMirror {
		t.Fatalf("mirrors=%v, want [%s]", entry["mirrors"], byohContainerdMirror)
	}
}
