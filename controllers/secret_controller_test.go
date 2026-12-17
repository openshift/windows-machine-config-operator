package controllers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openshift/windows-machine-config-operator/pkg/cluster"
	operatorcrypto "github.com/openshift/windows-machine-config-operator/pkg/crypto"
	"github.com/openshift/windows-machine-config-operator/pkg/nodeconfig"
	"github.com/openshift/windows-machine-config-operator/pkg/secrets"
)

// newTestSecretReconciler returns a SecretReconciler backed by a fake client pre-seeded with initObjs.
func newTestSecretReconciler(initObjs ...client.Object) *SecretReconciler {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjs...).Build()
	return &SecretReconciler{
		instanceReconciler: instanceReconciler{
			client: fc,
			log:    ctrl.Log.WithName("test"),
		},
	}
}

// newUserDataSecret creates a minimal windows-user-data Secret in the given namespace.
func newUserDataSecret(namespace, userData string) *core.Secret {
	return &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Name:      secrets.UserDataSecret,
			Namespace: namespace,
		},
		Data: map[string][]byte{
			"userData": []byte(userData),
		},
	}
}

// TestIsUserDataSecret verifies that isUserDataSecret matches secrets in both the Machine API and
// Cluster API namespaces, but not in unrelated namespaces.
func TestIsUserDataSecret(t *testing.T) {
	tests := []struct {
		name     string
		ns       string
		expected bool
	}{
		{
			name:     "Machine API namespace matches",
			ns:       cluster.MachineAPINamespace,
			expected: true,
		},
		{
			name:     "Cluster API namespace matches",
			ns:       cluster.ClusterAPINamespace,
			expected: true,
		},
		{
			name:     "Unrelated namespace does not match",
			ns:       "kube-system",
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newUserDataSecret(tt.ns, "data")
			assert.Equal(t, tt.expected, isUserDataSecret(s))
		})
	}
}

// TestIsClusterAPIEnabled verifies that isClusterAPIEnabled returns true only when the
// openshift-cluster-api namespace exists.
func TestIsClusterAPIEnabled(t *testing.T) {
	ctx := context.Background()

	t.Run("Namespace absent returns false", func(t *testing.T) {
		r := newTestSecretReconciler()
		enabled, err := r.isClusterAPIEnabled(ctx)
		require.NoError(t, err)
		assert.False(t, enabled)
	})

	t.Run("Namespace present returns true", func(t *testing.T) {
		ns := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: cluster.ClusterAPINamespace}}
		r := newTestSecretReconciler(ns)
		enabled, err := r.isClusterAPIEnabled(ctx)
		require.NoError(t, err)
		assert.True(t, enabled)
	})
}

// TestEnsureCAPIUserDataSecret verifies the create / no-op / update behaviour of ensureCAPIUserDataSecret.
func TestEnsureCAPIUserDataSecret(t *testing.T) {
	ctx := context.Background()
	const content = "<powershell>ssh-rsa AAAA...</powershell>"

	t.Run("Creates secret when absent in CAPI namespace", func(t *testing.T) {
		r := newTestSecretReconciler()
		src := newUserDataSecret(cluster.MachineAPINamespace, content)

		require.NoError(t, r.ensureCAPIUserDataSecret(ctx, src))

		got := &core.Secret{}
		require.NoError(t, r.client.Get(ctx,
			client.ObjectKey{Name: secrets.UserDataSecret, Namespace: cluster.ClusterAPINamespace}, got))
		assert.Equal(t, content, string(got.Data["userData"]))
		assert.Equal(t, cluster.ClusterAPINamespace, got.Namespace)
	})

	t.Run("No-op when CAPI secret already matches", func(t *testing.T) {
		existing := newUserDataSecret(cluster.ClusterAPINamespace, content)
		existing.ResourceVersion = "42"
		r := newTestSecretReconciler(existing)
		src := newUserDataSecret(cluster.MachineAPINamespace, content)

		require.NoError(t, r.ensureCAPIUserDataSecret(ctx, src))

		got := &core.Secret{}
		require.NoError(t, r.client.Get(ctx,
			client.ObjectKey{Name: secrets.UserDataSecret, Namespace: cluster.ClusterAPINamespace}, got))
		// ResourceVersion must be unchanged (no update was issued).
		assert.Equal(t, "42", got.ResourceVersion)
	})

	t.Run("Updates CAPI secret when content differs", func(t *testing.T) {
		existing := newUserDataSecret(cluster.ClusterAPINamespace, "old-data")
		existing.ResourceVersion = "1"
		r := newTestSecretReconciler(existing)
		src := newUserDataSecret(cluster.MachineAPINamespace, content)

		require.NoError(t, r.ensureCAPIUserDataSecret(ctx, src))

		got := &core.Secret{}
		require.NoError(t, r.client.Get(ctx,
			client.ObjectKey{Name: secrets.UserDataSecret, Namespace: cluster.ClusterAPINamespace}, got))
		assert.Equal(t, content, string(got.Data["userData"]))
	})
}

func TestGetEncryptedUsernameUsesExactKeyBytes(t *testing.T) {
	ctx := context.Background()
	_, key := newTestSSHKey(t)
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{Name: "byoh-node"},
		Status: core.NodeStatus{Addresses: []core.NodeAddress{{
			Type:    core.NodeInternalIP,
			Address: "10.0.0.1",
		}}},
	}
	instances := &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Name: "windows-instances", Namespace: "test"},
		Data:       map[string]string{"10.0.0.1": "username=byoh-user"},
	}

	r := newTestSecretReconciler(instances)
	r.watchNamespace = "test"

	encryptedUsername, err := r.getEncryptedUsername(ctx, *node, key)
	require.NoError(t, err)

	plaintext, err := operatorcrypto.DecryptFromJSONString(encryptedUsername, key)
	require.NoError(t, err)
	assert.Equal(t, "byoh-user", plaintext)

	differentEncoding := reencodeTestSSHKey(t, key)
	_, err = operatorcrypto.DecryptFromJSONString(encryptedUsername, differentEncoding)
	require.Error(t, err)
}

func TestInstanceFromNodeDecryptsUsernameAnnotation(t *testing.T) {
	ctx := context.Background()
	_, key := newTestSSHKey(t)
	encryptedUsername, err := operatorcrypto.EncryptToJSONString("byoh-user", key)
	require.NoError(t, err)

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name:        "byoh-node",
			Annotations: map[string]string{UsernameAnnotation: encryptedUsername},
		},
		Status: core.NodeStatus{Addresses: []core.NodeAddress{{
			Type:    core.NodeInternalIP,
			Address: "10.0.0.1",
		}}},
	}
	privateKey := newTestPrivateKeySecret("test", key)
	r := newTestSecretReconciler(node, privateKey)
	r.watchNamespace = "test"

	instance, err := r.instanceFromNode(ctx, node)
	require.NoError(t, err)
	require.NotNil(t, instance)
	assert.Equal(t, "byoh-user", instance.Username)
	assert.Equal(t, "10.0.0.1", instance.Address)
}

func TestUpdateUserDataRotatesAnnotations(t *testing.T) {
	ctx := context.Background()
	oldSigner, oldKey := newTestSSHKey(t)
	newSigner, newKey := newTestSSHKey(t)

	byohNode := newTestWindowsNode("byoh-node", "10.0.0.1", map[string]string{BYOHLabel: "true"})
	machineNode := newTestWindowsNode("machine-node", "10.0.0.2", nil)
	oldByUsername, err := operatorcrypto.EncryptToJSONString("byoh-user", oldKey)
	require.NoError(t, err)
	oldMachineUsername, err := operatorcrypto.EncryptToJSONString("machine-user", oldKey)
	require.NoError(t, err)
	oldHash := nodeconfig.CreatePubKeyHashAnnotation(oldSigner.PublicKey())
	byohNode.Annotations = map[string]string{
		UsernameAnnotation:              oldByUsername,
		nodeconfig.PubKeyHashAnnotation: oldHash,
	}
	machineNode.Annotations = map[string]string{
		UsernameAnnotation:              oldMachineUsername,
		nodeconfig.PubKeyHashAnnotation: oldHash,
	}

	instances := &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Name: "windows-instances", Namespace: "test"},
		Data:       map[string]string{"10.0.0.1": "username=byoh-user"},
	}
	privateKey := newTestPrivateKeySecret("test", newKey)
	expectedSecret := newUserDataSecret(cluster.MachineAPINamespace, "updated-user-data")
	r := newTestSecretReconciler(byohNode, machineNode, instances, privateKey, expectedSecret)
	r.watchNamespace = "test"

	require.NoError(t, r.updateUserData(ctx, newSigner, expectedSecret))

	updatedBYOH := &core.Node{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKey{Name: "byoh-node"}, updatedBYOH))
	username, err := operatorcrypto.DecryptFromJSONString(
		updatedBYOH.Annotations[UsernameAnnotation], newKey)
	require.NoError(t, err)
	assert.Equal(t, "byoh-user", username)
	assert.Equal(t, nodeconfig.CreatePubKeyHashAnnotation(newSigner.PublicKey()),
		updatedBYOH.Annotations[nodeconfig.PubKeyHashAnnotation])

	updatedMachine := &core.Node{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKey{Name: "machine-node"}, updatedMachine))
	assert.Empty(t, updatedMachine.Annotations[nodeconfig.PubKeyHashAnnotation])
	assert.Equal(t, oldMachineUsername, updatedMachine.Annotations[UsernameAnnotation])
}

func TestEquivalentSSHKeysSharePublicKeyHash(t *testing.T) {
	signer, key := newTestSSHKey(t)
	alternateEncoding := reencodeTestSSHKey(t, key)
	alternateSigner, err := ssh.ParsePrivateKey(alternateEncoding)
	require.NoError(t, err)

	assert.Equal(t,
		nodeconfig.CreatePubKeyHashAnnotation(signer.PublicKey()),
		nodeconfig.CreatePubKeyHashAnnotation(alternateSigner.PublicKey()))
}

func TestReconcileUserDataSecretSkipsReencodedPrivateKey(t *testing.T) {
	ctx := context.Background()
	signer, originalKey := newTestSSHKey(t)
	alternateKey := reencodeTestSSHKey(t, originalKey)
	alternateSigner, err := ssh.ParsePrivateKey(alternateKey)
	require.NoError(t, err)

	encryptedUsername, err := operatorcrypto.EncryptToJSONString("byoh-user", originalKey)
	require.NoError(t, err)
	publicKeyHash := nodeconfig.CreatePubKeyHashAnnotation(signer.PublicKey())
	node := newTestWindowsNode("byoh-node", "10.0.0.1", map[string]string{BYOHLabel: "true"})
	node.Annotations = map[string]string{
		UsernameAnnotation:              encryptedUsername,
		nodeconfig.PubKeyHashAnnotation: publicKeyHash,
	}

	instances := &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Name: "windows-instances", Namespace: "test"},
		Data:       map[string]string{"10.0.0.1": "username=byoh-user"},
	}
	privateKey := newTestPrivateKeySecret("test", alternateKey)
	// Stale userData forces the Secret reconciliation path even though the
	// public key is unchanged by the PEM re-encoding.
	existingSecret := newUserDataSecret(cluster.MachineAPINamespace, "old-user-data")
	r := newTestSecretReconciler(node, instances, privateKey, existingSecret)
	r.watchNamespace = "test"

	require.NoError(t, r.reconcileUserDataSecret(ctx))

	expectedUserData, err := secrets.GenerateUserData(r.platform, alternateSigner.PublicKey())
	require.NoError(t, err)
	updatedSecret := &core.Secret{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKey{
		Name:      secrets.UserDataSecret,
		Namespace: cluster.MachineAPINamespace,
	}, updatedSecret))
	assert.Equal(t, expectedUserData.Data["userData"], updatedSecret.Data["userData"])

	updatedNode := &core.Node{}
	require.NoError(t, r.client.Get(ctx, client.ObjectKey{Name: "byoh-node"}, updatedNode))
	assert.Equal(t, encryptedUsername, updatedNode.Annotations[UsernameAnnotation])
	assert.Equal(t, publicKeyHash, updatedNode.Annotations[nodeconfig.PubKeyHashAnnotation])

	// This records the pre-existing behavior: a PEM re-encoding with the same
	// public key does not rotate the username annotation. Supporting re-encoding
	// is a behavior change that should be tracked separately.
	_, err = operatorcrypto.DecryptFromJSONString(updatedNode.Annotations[UsernameAnnotation], originalKey)
	require.NoError(t, err)
}

func newTestSSHKey(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	return signer, keyPEM
}

func reencodeTestSSHKey(t *testing.T, keyPEM []byte) []byte {
	t.Helper()

	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block)
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	require.NoError(t, err)
	opensshBlock, err := ssh.MarshalPrivateKey(key, "test key")
	require.NoError(t, err)
	return pem.EncodeToMemory(opensshBlock)
}

func newTestPrivateKeySecret(namespace string, key []byte) *core.Secret {
	return &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Name:      secrets.PrivateKeySecret,
			Namespace: namespace,
		},
		Data: map[string][]byte{secrets.PrivateKeySecretKey: key},
	}
}

func newTestWindowsNode(name, address string, labels map[string]string) *core.Node {
	nodeLabels := map[string]string{core.LabelOSStable: "windows"}
	for key, value := range labels {
		nodeLabels[key] = value
	}
	return &core.Node{
		ObjectMeta: meta.ObjectMeta{Name: name, Labels: nodeLabels},
		Status: core.NodeStatus{Addresses: []core.NodeAddress{{
			Type:    core.NodeInternalIP,
			Address: address,
		}}},
	}
}
