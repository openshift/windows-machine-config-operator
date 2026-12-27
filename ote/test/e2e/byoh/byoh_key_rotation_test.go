package byoh

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/openpgp"
	"golang.org/x/crypto/openpgp/armor"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

// encryptUsernameForTest mirrors pkg/crypto.EncryptToJSONString to produce annotations as WMCO writes them.
func encryptUsernameForTest(t *testing.T, plaintext string, key []byte) string {
	t.Helper()
	buffer := bytes.NewBuffer(nil)
	encoder, err := armor.Encode(buffer, usernameArmorTag, nil)
	require.NoError(t, err)
	writer, err := openpgp.SymmetricallyEncrypt(encoder, key, nil, nil)
	require.NoError(t, err)
	_, err = writer.Write([]byte(plaintext))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, encoder.Close())
	encrypted := strings.TrimPrefix(buffer.String(), usernameArmorStartTag)
	encrypted = strings.TrimSuffix(encrypted, usernameArmorEndTag)
	encrypted = strings.Trim(encrypted, "\n")
	return strings.ReplaceAll(encrypted, "\n", usernameMarker)
}

func testPrivateKey(t *testing.T) []byte {
	t.Helper()
	key, err := winc.NewRSAPrivateKeyPEM()
	require.NoError(t, err)
	return key
}

// annotateForKey sets the annotations WMCO applies to a BYOH Node configured with the given key.
func annotateForKey(t *testing.T, node *corev1.Node, key []byte, username string) {
	t.Helper()
	hash, err := winc.PublicKeyHashFromPrivateKeyBytes(key)
	require.NoError(t, err)
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[winc.PubKeyHashAnno] = hash
	node.Annotations[usernameAnno] = encryptUsernameForTest(t, username, key)
}

func TestDecryptUsernameAnnotation(t *testing.T) {
	key, other := testPrivateKey(t), testPrivateKey(t)
	annotation := encryptUsernameForTest(t, "Administrator", key)

	username, err := decryptUsernameAnnotation(annotation, key)
	require.NoError(t, err)
	require.Equal(t, "Administrator", username)

	legacy := usernameArmorStartTag + "\n\n" + strings.ReplaceAll(annotation, usernameMarker, "\n") + "\n" + usernameArmorEndTag
	username, err = decryptUsernameAnnotation(legacy, key)
	require.NoError(t, err)
	require.Equal(t, "Administrator", username)

	_, err = decryptUsernameAnnotation(annotation, other)
	require.Error(t, err)
	_, err = decryptUsernameAnnotation("", key)
	require.Error(t, err)
}

func TestAuthorizeKeyCommand(t *testing.T) {
	authorizedKey, err := winc.AuthorizedKeyFromPrivateKey(testPrivateKey(t))
	require.NoError(t, err)
	command, err := authorizeKeyCommand(authorizedKey)
	require.NoError(t, err)
	require.Contains(t, command, "$key='"+authorizedKey+"'")
	require.Contains(t, command, "administrators_authorized_keys")
	require.Contains(t, command, "BYOH_OK")
	require.Contains(t, command, "Get-Content", "authorization must inspect the file line by line")
	require.Contains(t, command, "-ceq", "authorization must match the key as an exact line")
	require.NotContains(t, command, "Set-Content", "existing authorized keys must be kept")

	for _, malformed := range []string{"", "ssh-ed25519 AAAA", "ssh-rsa AAAA comment", "ssh-rsa AAAA'", "ssh-rsa AAAA$(x)", "ssh-rsa AAAA\nssh-rsa BBBB"} {
		_, err := authorizeKeyCommand(malformed)
		require.Error(t, err, "accepted %q", malformed)
	}
}

func TestMachineBackedWindowsNodes(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "byoh", Labels: map[string]string{"kubernetes.io/os": "windows", byohLabel: "true"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "machine", Labels: map[string]string{"kubernetes.io/os": "windows"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "linux", Labels: map[string]string{"kubernetes.io/os": "linux"}}},
	}
	require.Equal(t, []string{"machine"}, machineBackedWindowsNodes(nodes))
	require.Empty(t, machineBackedWindowsNodes(nodes[:1]))
}

func TestBYOHNodesKeyMismatches(t *testing.T) {
	key, other := testPrivateKey(t), testPrivateKey(t)
	usernames := map[string]string{"192.0.2.1": "Administrator"}
	newNode := func() corev1.Node {
		node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "byoh", Labels: map[string]string{byohLabel: "true"}},
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.1"}}}}
		annotateForKey(t, &node, key, "Administrator")
		return node
	}
	for name, tc := range map[string]struct {
		mutate func(*corev1.Node)
		want   string
	}{
		"matching":       {mutate: func(*corev1.Node) {}},
		"non-BYOH":       {mutate: func(n *corev1.Node) { n.Labels = nil; n.Annotations = nil }},
		"unregistered":   {mutate: func(n *corev1.Node) { n.Status.Addresses[0].Address = "192.0.2.9" }, want: "no matching windows-instances registration"},
		"stale hash":     {mutate: func(n *corev1.Node) { annotateForKey(t, n, other, "Administrator") }, want: "public key hash does not match"},
		"stale username": {mutate: func(n *corev1.Node) { n.Annotations[usernameAnno] = encryptUsernameForTest(t, "Administrator", other) }, want: "does not decrypt"},
		"wrong username": {mutate: func(n *corev1.Node) { n.Annotations[usernameAnno] = encryptUsernameForTest(t, "someone", key) }, want: "does not match the registration"},
	} {
		t.Run(name, func(t *testing.T) {
			node := newNode()
			tc.mutate(&node)
			mismatches, err := byohNodesKeyMismatches([]corev1.Node{node}, key, usernames)
			require.NoError(t, err)
			if tc.want == "" {
				require.Empty(t, mismatches)
				return
			}
			require.Len(t, mismatches, 1)
			require.Contains(t, mismatches[0], tc.want)
		})
	}
}

func TestUpgradeableConditionStatus(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "Other", "status": "False"},
			map[string]interface{}{"type": "Upgradeable", "status": "True"},
		}},
		"status": map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "Upgradeable", "status": "False"},
		}},
	}}
	spec, status, err := upgradeableConditionStatus(obj)
	require.NoError(t, err)
	require.Equal(t, "True", spec)
	require.Equal(t, "False", status)

	spec, status, err = upgradeableConditionStatus(&unstructured.Unstructured{Object: map[string]interface{}{}})
	require.NoError(t, err)
	require.Empty(t, spec)
	require.Empty(t, status)
}

type rotationTestFixture struct {
	rotation *byohKeyRotation
	client   *fake.Clientset
	reusable string
	checks   []string
	// syncAnnotationsOnSecretUpdate models WMCO's speed converging Node annotations
	// onto the current Secret. Tests of interrupted rotations set it false so the
	// annotations can lag the Secret, as they do before reconciliation completes.
	syncAnnotationsOnSecretUpdate bool
}

// rotationFixture reserves the disposable host from lifecycleFixture, adds a reusable BYOH Node and simulates WMCO
// re-annotating every BYOH Node whenever the private key Secret changes.
func rotationFixture(t *testing.T) *rotationTestFixture {
	t.Helper()
	f, client := lifecycleFixture(t)
	ctx := context.Background()
	original, replacement := testPrivateKey(t), testPrivateKey(t)

	selected, err := client.CoreV1().Nodes().Get(ctx, f.node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	annotateForKey(t, selected, original, f.username)
	_, err = client.CoreV1().Nodes().Update(ctx, selected, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.node = selected.DeepCopy()

	reusable := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "reusable-node", UID: "reusable", Labels: map[string]string{"kubernetes.io/os": "windows", byohLabel: "true"}},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.1"}}}}
	annotateForKey(t, reusable, original, "Administrator")
	_, err = client.CoreV1().Nodes().Create(ctx, reusable, metav1.CreateOptions{})
	require.NoError(t, err)

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: privateKeySecret, Namespace: winc.WMCONamespace, UID: "secret"},
		Data: map[string][]byte{privateKeySecretKey: original}}
	_, err = client.CoreV1().Secrets(winc.WMCONamespace).Create(ctx, secret, metav1.CreateOptions{})
	require.NoError(t, err)

	fixture := &rotationTestFixture{client: client, reusable: reusable.Name}
	f.checkHost = func(_ context.Context, command string) (string, error) {
		fixture.checks = append(fixture.checks, command)
		return "BYOH_OK", nil
	}
	fixture.rotation = &byohKeyRotation{core: client.CoreV1(), lifecycle: f, original: original, originalUID: secret.UID, replacement: replacement,
		upgradeable: func(context.Context) (string, string, error) { return "True", "True", nil }}
	fixture.rotation.registrations = fixture.rotation.registeredUsernames

	fixture.syncAnnotationsOnSecretUpdate = true
	client.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if !fixture.syncAnnotationsOnSecretUpdate {
			return false, nil, nil
		}
		key := action.(ktesting.UpdateAction).GetObject().(*corev1.Secret).Data[privateKeySecretKey]
		for _, name := range []string{selected.Name, reusable.Name} {
			node, err := client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("nodes"), "", name)
			if err != nil {
				continue
			}
			updated := node.(*corev1.Node).DeepCopy()
			annotateForKey(t, updated, key, "Administrator")
			require.NoError(t, client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), updated, ""))
		}
		return false, nil, nil
	})
	return fixture
}

func (fx *rotationTestFixture) secretKey(t *testing.T) []byte {
	t.Helper()
	secret, err := fx.client.CoreV1().Secrets(winc.WMCONamespace).Get(context.Background(), privateKeySecret, metav1.GetOptions{})
	require.NoError(t, err)
	return secret.Data[privateKeySecretKey]
}

func (fx *rotationTestFixture) requireNodesMatch(t *testing.T, key []byte) {
	t.Helper()
	nodes, err := fx.client.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	usernames, err := fx.rotation.registeredUsernames(context.Background())
	require.NoError(t, err)
	mismatches, err := byohNodesKeyMismatches(nodes.Items, key, usernames)
	require.NoError(t, err)
	require.Empty(t, mismatches)
}

func TestBYOHKeyRotationRotateAndRestore(t *testing.T) {
	fx := rotationFixture(t)
	r, ctx := fx.rotation, context.Background()

	require.NoError(t, r.verifyPreconditions(ctx))
	require.NoError(t, r.authorizeReplacement(ctx))
	require.Len(t, fx.checks, 1)
	authorizedKey, err := winc.AuthorizedKeyFromPrivateKey(r.replacement)
	require.NoError(t, err)
	require.Contains(t, fx.checks[0], authorizedKey)

	require.NoError(t, r.rotate(ctx))
	require.True(t, r.rotated)
	require.True(t, r.converged)
	require.False(t, r.restoreBeforeDeconfigure())
	require.False(t, r.restored)
	require.Equal(t, r.replacement, fx.secretKey(t))
	fx.requireNodesMatch(t, r.replacement)

	require.NoError(t, r.restore(ctx))
	require.False(t, r.rotated)
	require.True(t, r.restored)
	require.Equal(t, r.original, fx.secretKey(t))
	fx.requireNodesMatch(t, r.original)
}

func TestBYOHKeyRotationRestoreIsNoOpBeforeRotation(t *testing.T) {
	fx := rotationFixture(t)
	fx.client.ClearActions()
	require.NoError(t, fx.rotation.restore(context.Background()))
	require.True(t, fx.rotation.restored)
	require.Empty(t, fx.client.Actions())
}

func TestBYOHKeyRotationPreconditions(t *testing.T) {
	t.Run("machine-backed node", func(t *testing.T) {
		fx := rotationFixture(t)
		machine := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "machine-node", Labels: map[string]string{"kubernetes.io/os": "windows"}}}
		_, err := fx.client.CoreV1().Nodes().Create(context.Background(), machine, metav1.CreateOptions{})
		require.NoError(t, err)
		err = fx.rotation.verifyPreconditions(context.Background())
		require.ErrorContains(t, err, "Machine-backed Windows Nodes")
	})
	t.Run("stale BYOH annotations", func(t *testing.T) {
		fx := rotationFixture(t)
		node, err := fx.client.CoreV1().Nodes().Get(context.Background(), fx.reusable, metav1.GetOptions{})
		require.NoError(t, err)
		annotateForKey(t, node, fx.rotation.replacement, "Administrator")
		_, err = fx.client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.ErrorContains(t, fx.rotation.verifyPreconditions(context.Background()), "original key before rotation")
	})
	t.Run("no selected node", func(t *testing.T) {
		fx := rotationFixture(t)
		fx.rotation.lifecycle.node = nil
		require.ErrorContains(t, fx.rotation.verifyPreconditions(context.Background()), "configured selected Node")
	})
}

func TestBYOHKeyRotationRefusesForeignSecret(t *testing.T) {
	for name, mutate := range map[string]func(*corev1.Secret){
		"replaced secret": func(s *corev1.Secret) { s.UID = "foreign" },
		"unexpected key":  func(s *corev1.Secret) { s.Data[privateKeySecretKey] = []byte("foreign") },
	} {
		t.Run(name, func(t *testing.T) {
			fx := rotationFixture(t)
			secret, err := fx.client.CoreV1().Secrets(winc.WMCONamespace).Get(context.Background(), privateKeySecret, metav1.GetOptions{})
			require.NoError(t, err)
			mutate(secret)
			require.NoError(t, fx.client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), secret, winc.WMCONamespace))
			fx.client.ClearActions()

			require.ErrorContains(t, fx.rotation.rotate(context.Background()), "refusing update")
			require.True(t, fx.rotation.rotated, "an attempted rotation must still be restored")
			for _, action := range fx.client.Actions() {
				require.NotEqual(t, "update", action.GetVerb(), "foreign Secret was overwritten")
			}
		})
	}
}

func TestBYOHKeyRotationConfirmsUncertainWrites(t *testing.T) {
	t.Run("lost response after applied write", func(t *testing.T) {
		fx := rotationFixture(t)
		fx.client.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
			secret := action.(ktesting.UpdateAction).GetObject().(*corev1.Secret)
			require.NoError(t, fx.client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), secret, winc.WMCONamespace))
			return true, nil, errors.New("connection reset")
		})
		require.NoError(t, fx.rotation.setSecret(context.Background(), fx.rotation.replacement))
		require.Equal(t, fx.rotation.replacement, fx.secretKey(t))
	})
	t.Run("rejected write", func(t *testing.T) {
		fx := rotationFixture(t)
		fx.client.PrependReactor("update", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("conflict")
		})
		err := fx.rotation.rotate(context.Background())
		require.ErrorContains(t, err, "update not confirmed")
		require.True(t, fx.rotation.rotated)
		require.Equal(t, fx.rotation.original, fx.secretKey(t))
	})
}

func TestBYOHKeyRotationRestoreBeforeDeconfigureGuard(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rotated   bool
		converged bool
		want      bool
	}{{
		name: "no replacement written needs no pre-deconfiguration restore",
	}, {
		name:    "unconfirmed rotation must restore before deconfiguration",
		rotated: true,
		want:    true,
	}, {
		name:      "confirmed rotation deconfigures before restore",
		rotated:   true,
		converged: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := &byohKeyRotation{rotated: tc.rotated, converged: tc.converged}
			require.Equal(t, tc.want, rotation.restoreBeforeDeconfigure())
		})
	}
}

func TestBYOHKeyRotationNonConvergedRotationNeedsRestoreBeforeDeconfigure(t *testing.T) {
	fx := rotationFixture(t)
	r, ctx := fx.rotation, context.Background()

	require.NoError(t, r.verifyPreconditions(ctx))
	require.NoError(t, r.authorizeReplacement(ctx))
	// Model a rotation that wrote the replacement Secret but never converged: WMCO keeps
	// reporting Upgradeable=False, so waitForKey cannot confirm the username annotations
	// onto the replacement key before the spec is canceled.
	r.upgradeable = func(context.Context) (string, string, error) { return "False", "False", nil }
	rotateCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	require.Error(t, r.rotate(rotateCtx))
	require.True(t, r.rotated)
	require.False(t, r.converged)
	require.True(t, r.restoreBeforeDeconfigure())
	require.Equal(t, r.replacement, fx.secretKey(t))

	// Cleanup in this state must restore the original key while the registration is
	// still present: withdrawing first would leave annotations no key can decrypt.
	registered, err := r.lifecycle.registrationPresent(ctx)
	require.NoError(t, err)
	require.True(t, registered, "the selected host registration must still be present")
	// The cleanup path runs against a responsive cluster again: WMCO reports Upgradeable
	// once the original Secret is back in place.
	r.upgradeable = func(context.Context) (string, string, error) { return "True", "True", nil }
	restoreCtx, restoreCancel := context.WithTimeout(ctx, 30*time.Second)
	defer restoreCancel()
	require.NoError(t, r.restore(restoreCtx))
	require.True(t, r.restored)
	require.False(t, r.restoreBeforeDeconfigure())
	require.Equal(t, r.original, fx.secretKey(t))
	fx.requireNodesMatch(t, r.original)
}

// withdrawKeyObserver records which private key the Secret holds at the moment the
// registration ConfigMap is updated, which is the withdrawal point of deconfiguration.
// withdrawObservation records what the cleanup must have reached at the moment the
// registration ConfigMap is withdrawn: which private key the Secret holds, and which
// key the selected Node's annotations carry.
type withdrawObservation struct {
	secretKey       string
	nodeAnnotations string
}

func withdrawObserver(t *testing.T, fx *rotationTestFixture) *withdrawObservation {
	t.Helper()
	observed := &withdrawObservation{}
	fx.client.PrependReactor("update", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if cm.Name != suppliedInstances || cm.Namespace != winc.WMCONamespace {
			return false, nil, nil
		}
		// Reactors run under the fake clientset's action lock, so the Secret and the
		// Node are read through the tracker directly: a typed client call from inside
		// the reactor would re-enter the reactor chain and deadlock.
		secretObj, err := fx.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), winc.WMCONamespace, privateKeySecret)
		if err != nil {
			return false, nil, err
		}
		key := secretObj.(*corev1.Secret).Data[privateKeySecretKey]
		switch {
		case secretEqual(key, fx.rotation.original):
			observed.secretKey = "original"
		case secretEqual(key, fx.rotation.replacement):
			observed.secretKey = "replacement"
		default:
			observed.secretKey = "unexpected"
		}
		nodeName := fx.rotation.lifecycle.node.Name
		node, err := fx.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("nodes"), "", nodeName)
		if err != nil {
			observed.nodeAnnotations = "node-gone"
			return false, nil, nil
		}
		observed.nodeAnnotations = annotationKeyState(t, fx, node.(*corev1.Node).Annotations[winc.PubKeyHashAnno])
		require.NoError(t, fx.client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", nodeName))
		return false, nil, nil
	})
	return observed
}

func annotationKeyState(t *testing.T, fx *rotationTestFixture, hash string) string {
	t.Helper()
	originalHash, err := winc.PublicKeyHashFromPrivateKeyBytes(fx.rotation.original)
	require.NoError(t, err)
	replacementHash, err := winc.PublicKeyHashFromPrivateKeyBytes(fx.rotation.replacement)
	require.NoError(t, err)
	switch hash {
	case originalHash:
		return "original"
	case replacementHash:
		return "replacement"
	default:
		return "unexpected"
	}
}

func selectedNodeAnnotationKeyState(t *testing.T, fx *rotationTestFixture) string {
	t.Helper()
	node, err := fx.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("nodes"), "", fx.rotation.lifecycle.node.Name)
	require.NoError(t, err)
	return annotationKeyState(t, fx, node.(*corev1.Node).Annotations[winc.PubKeyHashAnno])
}

func byohRotationCleanupFixture(t *testing.T) (*rotationTestFixture, *withdrawObservation) {
	t.Helper()
	fx := rotationFixture(t)
	observed := withdrawObserver(t, fx)
	// The selected Node stays alive until the registration is withdrawn; the observer
	// removes it at that moment, as WMCO does, so its annotation state is observable
	// at the withdrawal point instead of being pre-deleted away.
	return fx, observed
}

func TestBYOHKeyRotationCleanupRestoresBeforeWithdrawalWhenUnconverged(t *testing.T) {
	fx, obs := byohRotationCleanupFixture(t)
	r, ctx := fx.rotation, context.Background()

	// Model the interrupted rotation from issue #4894 verbatim: the replacement
	// Secret write committed, but WMCO never re-encrypted the Node annotations onto
	// it, so they still carry the original key while the Secret holds the replacement.
	fx.syncAnnotationsOnSecretUpdate = false
	require.NoError(t, r.authorizeReplacement(ctx))
	r.rotated = true
	require.NoError(t, r.setSecret(ctx, r.replacement))
	require.True(t, r.restoreBeforeDeconfigure())
	require.Equal(t, "replacement", keyState(t, fx))
	require.Equal(t, "original", selectedNodeAnnotationKeyState(t, fx),
		"the interrupted rotation must leave original-encrypted Node annotations")

	require.NoError(t, byohKeyRotationCleanup(ctx, fx.rotation.lifecycle, r))
	require.Equal(t, "original", obs.secretKey,
		"the original key must be back before the registration is withdrawn")
	require.Equal(t, "original", obs.nodeAnnotations,
		"the Node annotations must be confirmed on the original key before withdrawal")
	require.Equal(t, "original", keyState(t, fx))
	require.True(t, fx.rotation.lifecycle.cleanupDeconfigured)
	require.True(t, r.restored)
}

func TestBYOHKeyRotationCleanupDeconfiguresBeforeRestoreWhenConverged(t *testing.T) {
	fx, obs := byohRotationCleanupFixture(t)
	r, ctx := fx.rotation, context.Background()

	require.NoError(t, r.verifyPreconditions(ctx))
	require.NoError(t, r.authorizeReplacement(ctx))
	require.NoError(t, r.rotate(ctx))
	require.True(t, r.converged)
	require.False(t, r.restoreBeforeDeconfigure())

	require.NoError(t, byohKeyRotationCleanup(ctx, fx.rotation.lifecycle, r))
	require.Equal(t, "replacement", obs.secretKey,
		"a converged rotation must deconfigure with the replacement key still installed")
	require.Equal(t, "replacement", obs.nodeAnnotations,
		"a converged rotation deconfigures with the annotations still on the replacement key")
	require.Equal(t, "original", keyState(t, fx))
	require.True(t, fx.rotation.lifecycle.cleanupDeconfigured)
	require.True(t, r.restored)
}

func keyState(t *testing.T, fx *rotationTestFixture) string {
	t.Helper()
	secret, err := fx.client.CoreV1().Secrets(winc.WMCONamespace).Get(context.Background(), privateKeySecret, metav1.GetOptions{})
	require.NoError(t, err)
	key := secret.Data[privateKeySecretKey]
	switch {
	case secretEqual(key, fx.rotation.original):
		return "original"
	case secretEqual(key, fx.rotation.replacement):
		return "replacement"
	default:
		return "unexpected"
	}
}

// reannotateNodesForKey rewrites the pub-key-hash and username annotations of every
// fixture Node for the given key, modeling a WMCO reconcile completing mid-test.
func reannotateNodesForKey(t *testing.T, fx *rotationTestFixture, key []byte) {
	t.Helper()
	for _, name := range []string{fx.rotation.lifecycle.node.Name, fx.reusable} {
		node, err := fx.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("nodes"), "", name)
		if err != nil {
			continue
		}
		updated := node.(*corev1.Node).DeepCopy()
		annotateForKey(t, updated, key, "Administrator")
		require.NoError(t, fx.client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), updated, ""))
	}
}

// TestBYOHKeyRotationRestoreRevalidatesFreshAnnotationsAfterSignal covers the race the
// issue #4894 review found: a straggler replacement reconcile finishing while a restore
// is being confirmed rewrites the Node annotations onto the replacement key while the
// completion signal still reads Upgradeable=True. The confirmation reads the annotation
// state after the completion signal, twice, so the straggler state is rejected and the
// restore only succeeds once a fresh full pass proves the original key everywhere.
func TestBYOHKeyRotationRestoreRevalidatesFreshAnnotationsAfterSignal(t *testing.T) {
	fx := rotationFixture(t)
	r, ctx := fx.rotation, context.Background()

	require.NoError(t, r.verifyPreconditions(ctx))
	require.NoError(t, r.authorizeReplacement(ctx))
	require.NoError(t, r.rotate(ctx))

	calls := 0
	r.upgradeable = func(context.Context) (string, string, error) {
		calls++
		if calls == 1 {
			// The straggler: a replacement-key reconcile completes during the restore
			// and rewrites the annotations, while Upgradeable still reports True.
			reannotateNodesForKey(t, fx, r.replacement)
		}
		if calls == 2 {
			// The reconcile triggered by the restored original Secret catches up and
			// re-encrypts the annotations back onto the original key.
			reannotateNodesForKey(t, fx, r.original)
		}
		return "True", "True", nil
	}

	require.NoError(t, r.restore(ctx))
	require.True(t, r.restored)
	require.GreaterOrEqual(t, calls, 2, "the straggler annotation state must be rejected and revalidated, not confirmed on the first signal")

	// The live annotations end on the original key, not merely the Secret.
	nodes, err := fx.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	usernames, err := r.registrations(ctx)
	require.NoError(t, err)
	remaining, checkErr := byohNodesKeyMismatches(nodes.Items, r.original, usernames)
	require.NoError(t, checkErr)
	require.Empty(t, remaining, "fresh Node annotations must reflect the original key: %v", remaining)
}
