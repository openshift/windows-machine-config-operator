//go:build legacy

package crypto

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/openpgp"
	"golang.org/x/crypto/openpgp/armor"
)

// WMCO release-5.0 and release-5.1 use golang.org/x/crypto v0.58.0, whose
// openpgp package is the historical reader exercised by this test.
func TestLegacyReaderDecryptsCurrentWriter(t *testing.T) {
	passphrase := []byte("synthetic-openpgp-passphrase-v1\n")
	const plaintext = "legacy-compatibility-user"

	encrypted, err := EncryptToJSONString(plaintext, passphrase)
	require.NoError(t, err)

	armored := strings.ReplaceAll(encrypted, wmcoMarker, "\n")
	if !strings.HasPrefix(armored, startTag) {
		armored = startTag + "\n\n" + armored + "\n" + endTag
	}

	block, err := armor.Decode(strings.NewReader(armored))
	require.NoError(t, err)

	attempted := false
	prompt := func(keys []openpgp.Key, symmetric bool) ([]byte, error) {
		if !symmetric {
			return nil, fmt.Errorf("message is not symmetrically encrypted")
		}
		if attempted {
			return nil, fmt.Errorf("invalid passphrase")
		}
		attempted = true
		return passphrase, nil
	}

	message, err := openpgp.ReadMessage(block.Body, nil, prompt, nil)
	require.NoError(t, err)
	decrypted, err := io.ReadAll(message.UnverifiedBody)
	require.NoError(t, err)

	assert.Equal(t, plaintext, string(decrypted))
}
