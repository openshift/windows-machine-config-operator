package olm

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGenerateCatalogSourceYAML(t *testing.T) {
	catalogSource := generateCatalogSourceYAML("wmco-catalog", "winc-namespace-test",
		"wmco-registry.openshift-windows-machine-config-operator.svc:50051", "Windows Machine Config Operator")

	assert.Contains(t, catalogSource, "kind: CatalogSource\n")
	assert.Contains(t, catalogSource, "  name: wmco-catalog\n")
	assert.Contains(t, catalogSource, "  namespace: winc-namespace-test\n")
	assert.Contains(t, catalogSource, "  sourceType: grpc\n")
	assert.Contains(t, catalogSource, "  address: wmco-registry.openshift-windows-machine-config-operator.svc:50051\n")
}

func TestGenerateCatalogSourceImageYAML(t *testing.T) {
	catalogSource := generateCatalogSourceImageYAML("wmco-catalog", "winc-namespace-test",
		"registry.example.com:5000/wmco-index:latest", "Windows Machine Config Operator")

	assert.Contains(t, catalogSource, "kind: CatalogSource\n")
	assert.Contains(t, catalogSource, "  name: wmco-catalog\n")
	assert.Contains(t, catalogSource, "  namespace: winc-namespace-test\n")
	assert.Contains(t, catalogSource, "  sourceType: grpc\n")
	assert.Contains(t, catalogSource, "  image: registry.example.com:5000/wmco-index:latest\n")
	// An image-backed catalog must not also carry an address.
	assert.NotContains(t, catalogSource, "address:")
}

func TestGenerateOLMYAMLs(t *testing.T) {
	subscription := generateSubscriptionYAML("winc-namespace-test", "certified-operators", "openshift-marketplace", "stable")
	assert.Contains(t, subscription, "  channel: \"stable\"\n")
	// A channel such as 4.19 must stay a YAML string, or the apiserver rejects the Subscription.
	assert.Contains(t, generateSubscriptionYAML("ns", "src", "src-ns", "4.19"), "  channel: \"4.19\"\n")
	// A packagemanifests catalog exposes its channel without a name; the Subscription must omit it.
	assert.NotContains(t, generateSubscriptionYAML("ns", "src", "src-ns", ""), "channel:")
	assert.Contains(t, subscription, "kind: Subscription")
	assert.Contains(t, subscription, "  namespace: winc-namespace-test\n")
	assert.Contains(t, subscription, "  name: windows-machine-config-operator\n")
	assert.Contains(t, subscription, "  source: certified-operators\n")
	assert.Contains(t, subscription, "  sourceNamespace: openshift-marketplace\n")

	operatorGroup := generateOperatorGroupYAML("winc-namespace-test")
	assert.Contains(t, operatorGroup, "kind: OperatorGroup")
	assert.Contains(t, operatorGroup, "  name: windows-machine-config-operator\n")
	assert.Contains(t, operatorGroup, "  targetNamespaces:\n  - winc-namespace-test\n")
}
