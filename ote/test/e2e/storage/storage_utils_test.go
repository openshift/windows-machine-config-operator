package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratePVCYAML(t *testing.T) {
	manifest := generatePVCYAML("pvc1", "winc-66352", "fast-66352", "ReadWriteOnce", "500Mi")
	for _, want := range []string{
		"kind: PersistentVolumeClaim",
		"  name: pvc1\n",
		"  namespace: winc-66352\n",
		"  storageClassName: fast-66352\n",
		"  - ReadWriteOnce\n",
		"      storage: 500Mi\n",
	} {
		assert.Contains(t, manifest, want)
	}
}

func TestGenerateStorageClassYAML(t *testing.T) {
	tests := []struct {
		platform    string
		provisioner string
	}{
		{platform: "azure", provisioner: "file.csi.azure.com"},
		{platform: "vsphere", provisioner: "csi.vsphere.vmware.com"},
	}
	for _, tt := range tests {
		t.Run(tt.platform, func(t *testing.T) {
			manifest, err := generateStorageClassYAML(tt.platform, "fast-66352")
			require.NoError(t, err)
			assert.Contains(t, manifest, "kind: StorageClass")
			assert.Contains(t, manifest, "  name: fast-66352\n")
			assert.Contains(t, manifest, "provisioner: "+tt.provisioner+"\n")
			assert.Contains(t, manifest, `csi.storage.k8s.io/fstype: "ntfs"`)
		})
	}

	_, err := generateStorageClassYAML("aws", "fast-66352")
	assert.Error(t, err)
}

func TestWindowsCSIDriverManifest(t *testing.T) {
	tests := []struct {
		platform   string
		driverName string
	}{
		{platform: "azure", driverName: "azure-file-csi-driver-node-windows"},
		{platform: "vsphere", driverName: "vmware-vsphere-csi-driver-node-windows"},
	}
	for _, tt := range tests {
		t.Run(tt.platform, func(t *testing.T) {
			manifest, err := windowsCSIDriverManifest(tt.platform)
			require.NoError(t, err)
			assert.Contains(t, manifest, "kind: DaemonSet")
			assert.Contains(t, manifest, "  name: "+tt.driverName+"\n")
			assert.Contains(t, manifest, "  namespace: "+csiDriverNamespace+"\n")
			assert.Contains(t, manifest, "        kubernetes.io/os: windows\n")
		})
	}

	_, err := windowsCSIDriverManifest("aws")
	assert.Error(t, err)
}
