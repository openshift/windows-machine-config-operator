package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestEncryptDecrypt(t *testing.T) {
	simplePassphrase := []byte("Super secr3t!")
	rsaPassphrase, _ := generatePrivateKey()

	testCases := []struct {
		name           string
		input          string
		encryptKey     []byte
		decryptKey     []byte
		expectedOut    string
		expectedEncErr bool
		expectedDecErr bool
	}{
		// error cases
		{
			name:           "nil encryption key",
			input:          "core",
			encryptKey:     nil,
			decryptKey:     simplePassphrase,
			expectedOut:    "",
			expectedEncErr: true,
			expectedDecErr: false,
		},
		{
			name:           "nil decryption key",
			input:          "core",
			encryptKey:     simplePassphrase,
			decryptKey:     nil,
			expectedOut:    "",
			expectedEncErr: false,
			expectedDecErr: true,
		},
		{
			name:           "decrypt attempt with wrong key",
			input:          "core",
			encryptKey:     simplePassphrase,
			decryptKey:     rsaPassphrase,
			expectedOut:    "",
			expectedEncErr: false,
			expectedDecErr: true,
		},
		// happy path
		{
			name:           "simple key",
			input:          "core",
			encryptKey:     simplePassphrase,
			decryptKey:     simplePassphrase,
			expectedOut:    "core",
			expectedEncErr: false,
			expectedDecErr: false,
		},
		{
			name:           "complex key",
			input:          "Administrator_01",
			encryptKey:     rsaPassphrase,
			decryptKey:     rsaPassphrase,
			expectedOut:    "Administrator_01",
			expectedEncErr: false,
			expectedDecErr: false,
		},
		{
			name:           "empty input data",
			input:          "",
			encryptKey:     rsaPassphrase,
			decryptKey:     rsaPassphrase,
			expectedOut:    "",
			expectedEncErr: false,
			expectedDecErr: false,
		},
		{
			name:           "empty key data",
			input:          "Administrator_01",
			encryptKey:     []byte{},
			decryptKey:     []byte{},
			expectedOut:    "Administrator_01",
			expectedEncErr: false,
			expectedDecErr: false,
		},
	}

	// Ensure symmetric key cryptography functions as expected
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			cipherText, err := encrypt(test.input, test.encryptKey)
			if test.expectedEncErr {
				assert.Error(t, err)
				return
			}

			out, err := decrypt(cipherText, test.decryptKey)
			if test.expectedDecErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expectedOut, out)
		})
	}

	// Ensure decrypting non-encrypted data fails
	t.Run("decrypt non-encrypted data", func(t *testing.T) {
		// Not a PGP armored block of data
		badCipherBlock := "HELLO"
		// Data inside block is not a base64 encoded string
		badCipherData := "-----BEGIN ENCRYPTED DATA-----\n\nbadData\n-----END ENCRYPTED DATA------"

		for _, cipher := range []string{badCipherBlock, badCipherData} {
			_, err := decrypt(cipher, rsaPassphrase)
			assert.Error(t, err)
		}
	})
}

func TestUpgradePathDecrypt(t *testing.T) {
	simplePassphrase := []byte("secret key")
	rsaPassphrase, _ := generatePrivateKey()

	testCases := []struct {
		name           string
		input          string
		encryptKey     []byte
		decryptKey     []byte
		expectedOut    string
		expectedEncErr bool
		expectedDecErr bool
	}{
		// happy path
		{
			name:           "decrypt previous version encrypted key",
			input:          "Administrator",
			encryptKey:     simplePassphrase,
			decryptKey:     simplePassphrase,
			expectedOut:    "Administrator",
			expectedEncErr: false,
			expectedDecErr: false,
		},
		// error case
		{
			name:           "decrypt attempt with wrong key",
			input:          "Administrator",
			encryptKey:     simplePassphrase,
			decryptKey:     rsaPassphrase,
			expectedOut:    "",
			expectedEncErr: false,
			expectedDecErr: true,
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			cipherText, err := generateBuggyEncryptedString(test.input, test.encryptKey)
			if test.expectedEncErr {
				assert.Error(t, err)
				return
			}

			out, err := DecryptFromJSONString(cipherText, test.decryptKey)
			if test.expectedDecErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expectedOut, out)
		})
	}
}

// generatePrivateKey generates a random RSA private key
func generatePrivateKey() ([]byte, error) {
	var keyData []byte
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		return nil, fmt.Errorf("error generating key: %w", err)
	}
	var privateKey = &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}
	buf := bytes.NewBuffer(keyData)
	err = pem.Encode(buf, privateKey)
	if err != nil {
		return nil, fmt.Errorf("error encoding generated private key: %w", err)
	}
	return buf.Bytes(), nil
}

// generateBuggyEncryptedString encrypt given string and returns it without modifying it
// In older WMCO version encrypted string has extra tags. When we try to decrypt older
// version( WMCO 3.1.0 and below) encrypted string in newer version we need to make sure we are
// handling it properly in our code. This function generates encrypted string with tags and
// helps to validate this case.
func generateBuggyEncryptedString(plaintext string, key []byte) (string, error) {
	if key == nil {
		return "", fmt.Errorf("encryption passphrase cannot be nil")
	}

	// Prepare PGP block with a wrapper tag around the encrypted data
	tag := "ENCRYPTED DATA"
	msgBuffer := bytes.NewBuffer(nil)
	encoder, err := armor.Encode(msgBuffer, tag, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create armor block with tag %s: %w", tag, err)
	}

	writer, err := openpgp.SymmetricallyEncrypt(encoder, key, nil, nil)
	if err != nil {
		return "", fmt.Errorf("failure during encryption: %w", err)
	}
	_, err = writer.Write([]byte(plaintext))
	if err != nil {
		// Prevent leak in case of stream failure
		encoder.Close()
		return "", err
	}
	// Both writers must be closed before reading the bytes written to the buffer
	writer.Close()
	encoder.Close()

	return string(msgBuffer.Bytes()), nil
}

type compatibilityFixtureMetadata struct {
	PassphraseFile string `json:"passphrase_file"`
	PlaintextFile  string `json:"plaintext_file"`
	Fixtures       []struct {
		Name   string `json:"name"`
		File   string `json:"file"`
		SHA256 string `json:"sha256"`
	} `json:"fixtures"`
}

func TestHistoricalCompatibilityFixtures(t *testing.T) {
	metadataBytes, err := os.ReadFile("testdata/openpgp/fixtures.json")
	require.NoError(t, err)

	var metadata compatibilityFixtureMetadata
	require.NoError(t, json.Unmarshal(metadataBytes, &metadata))
	require.NotEmpty(t, metadata.Fixtures)

	passphrase, err := os.ReadFile("testdata/openpgp/" + metadata.PassphraseFile)
	require.NoError(t, err)
	expectedPlaintext, err := os.ReadFile("testdata/openpgp/" + metadata.PlaintextFile)
	require.NoError(t, err)

	for _, fixture := range metadata.Fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			fixtureBytes, err := os.ReadFile("testdata/openpgp/" + fixture.File)
			require.NoError(t, err)

			digest := sha256.Sum256(fixtureBytes)
			require.Equal(t, fixture.SHA256, hex.EncodeToString(digest[:]))

			plaintext, err := DecryptFromJSONString(string(fixtureBytes), passphrase)
			require.NoError(t, err)
			assert.Equal(t, string(expectedPlaintext), plaintext)
		})
	}
}

func TestAnnotationRepresentation(t *testing.T) {
	const username = "Administrator_01"
	passphrase := []byte("synthetic-openpgp-passphrase-v1\n")

	encrypted, err := EncryptToJSONString(username, passphrase)
	require.NoError(t, err)
	require.Contains(t, encrypted, wmcoMarker)
	require.NotContains(t, encrypted, "\n")
	require.NotContains(t, encrypted, startTag)
	require.NotContains(t, encrypted, endTag)

	plaintext, err := DecryptFromJSONString(encrypted, passphrase)
	require.NoError(t, err)
	assert.Equal(t, username, plaintext)
}

func TestExactPrivateKeyBytesAreThePassphrase(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	pkcs1PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	opensshBlock, err := ssh.MarshalPrivateKey(key, "synthetic compatibility key")
	require.NoError(t, err)
	opensshPEM := pem.EncodeToMemory(opensshBlock)
	require.NotEqual(t, string(pkcs1PEM), string(opensshPEM))

	const username = "Administrator_01"
	pkcs1Ciphertext, err := EncryptToJSONString(username, pkcs1PEM)
	require.NoError(t, err)
	plaintext, err := DecryptFromJSONString(pkcs1Ciphertext, pkcs1PEM)
	require.NoError(t, err)
	assert.Equal(t, username, plaintext)

	_, err = DecryptFromJSONString(pkcs1Ciphertext, opensshPEM)
	require.Error(t, err, "different PEM encodings must not decrypt")

	opensshCiphertext, err := EncryptToJSONString(username, opensshPEM)
	require.NoError(t, err)
	_, err = DecryptFromJSONString(opensshCiphertext, pkcs1PEM)
	require.Error(t, err, "different PEM encodings must not decrypt")
}

func TestDecryptRejectsNonSymmetricMessages(t *testing.T) {
	passphrase := []byte("synthetic-openpgp-passphrase-v1\n")
	entity, err := openpgp.NewEntity("synthetic", "", "compatibility@example.test", nil)
	require.NoError(t, err)

	testCases := []struct {
		name    string
		message string
	}{
		{
			name:    "signed-only message",
			message: signedOnlyMessage(t, entity, passphrase),
		},
		{
			name:    "public-key encrypted message",
			message: publicKeyEncryptedMessage(t, entity, passphrase),
		},
		{
			name:    "symmetrically encrypted and signed message",
			message: symmetricEncryptedSignedMessage(t, entity, passphrase),
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			plaintext, err := decrypt(test.message, passphrase)
			require.Error(t, err)
			assert.Empty(t, plaintext)
		})
	}
}

func TestDecryptRejectsMalformedAndUnauthenticatedMessages(t *testing.T) {
	passphrase, err := os.ReadFile("testdata/openpgp/passphrase.txt")
	require.NoError(t, err)

	testCases := []struct {
		name    string
		message string
	}{
		{
			name:    "random armor body",
			message: armorMessage(t, []byte("not an openpgp message")),
		},
		{
			name:    "tampered ciphertext",
			message: mutateCurrentFixture(t, func(body []byte) []byte { body[len(body)/2] ^= 1; return body }),
		},
		{
			name:    "truncated ciphertext",
			message: mutateCurrentFixture(t, func(body []byte) []byte { return body[:len(body)-10] }),
		},
		{
			name:    "missing integrity protection",
			message: unauthenticatedSymmetricMessage(t, passphrase),
		},
		{
			name:    "AEAD encrypted message",
			message: aeadSymmetricMessage(t, passphrase),
		},
		{
			name:    "marker packet before encrypted data",
			message: markerPrefixedCurrentFixture(t),
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			plaintext, err := decrypt(test.message, passphrase)
			require.Error(t, err)
			assert.Empty(t, plaintext)
		})
	}
}

func TestArmorChecksumValidation(t *testing.T) {
	passphrase, err := os.ReadFile("testdata/openpgp/passphrase.txt")
	require.NoError(t, err)
	expectedPlaintext, err := os.ReadFile("testdata/openpgp/plaintext.txt")
	require.NoError(t, err)

	t.Run("valid checksum", func(t *testing.T) {
		plaintext, err := DecryptFromJSONString(readCurrentFixture(t), passphrase)
		require.NoError(t, err)
		assert.Equal(t, string(expectedPlaintext), plaintext)
	})

	t.Run("missing checksum is accepted", func(t *testing.T) {
		armored := removeArmorChecksum(t, readCurrentFixture(t))
		plaintext, err := DecryptFromJSONString(armored, passphrase)
		require.NoError(t, err)
		assert.Equal(t, string(expectedPlaintext), plaintext)
	})

	t.Run("tampered checksum", func(t *testing.T) {
		armored := tamperArmorChecksum(t, readCurrentFixture(t))
		plaintext, err := DecryptFromJSONString(armored, passphrase)
		require.Error(t, err)
		assert.Empty(t, plaintext)
	})

	t.Run("first checksum line is authoritative", func(t *testing.T) {
		armored := duplicateArmorChecksum(t, readCurrentFixture(t), false)
		plaintext, err := DecryptFromJSONString(armored, passphrase)
		require.NoError(t, err)
		assert.Equal(t, string(expectedPlaintext), plaintext)
	})

	t.Run("invalid first checksum is rejected", func(t *testing.T) {
		armored := duplicateArmorChecksum(t, readCurrentFixture(t), true)
		_, err := DecryptFromJSONString(armored, passphrase)
		require.Error(t, err)
	})
}

func TestDecryptRejectsArgon2S2K(t *testing.T) {
	passphrase, err := os.ReadFile("testdata/openpgp/passphrase.txt")
	require.NoError(t, err)

	plaintext, err := DecryptFromJSONString(argon2S2KMessage(t), passphrase)
	require.ErrorContains(t, err, "unsupported S2K mode 4")
	assert.Empty(t, plaintext)
}

func TestCloseBodyPropagatesCloseError(t *testing.T) {
	require.Error(t, closeBody(failingCloseReader{}))
}

func FuzzDecryptFromJSONString(f *testing.F) {
	fixture, err := os.ReadFile("testdata/openpgp/current-trimmed.txt")
	require.NoError(f, err)
	passphrase, err := os.ReadFile("testdata/openpgp/passphrase.txt")
	require.NoError(f, err)

	f.Add(string(fixture), passphrase)
	f.Add("not-an-armor-block", []byte("wrong-passphrase"))
	f.Add("", []byte{})

	f.Fuzz(func(t *testing.T, encrypted string, key []byte) {
		plaintext, err := DecryptFromJSONString(encrypted, key)
		if err == nil {
			require.NotEmpty(t, plaintext)
		}
	})
}

func signedOnlyMessage(t *testing.T, entity *openpgp.Entity, plaintext []byte) string {
	t.Helper()

	message := bytes.NewBuffer(nil)
	writer, err := openpgp.Sign(message, entity, nil, nil)
	require.NoError(t, err)
	_, err = writer.Write(plaintext)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return armorMessage(t, message.Bytes())
}

func publicKeyEncryptedMessage(t *testing.T, entity *openpgp.Entity, plaintext []byte) string {
	t.Helper()

	message := bytes.NewBuffer(nil)
	writer, err := openpgp.Encrypt(message, []*openpgp.Entity{entity}, nil, nil, nil)
	require.NoError(t, err)
	_, err = writer.Write(plaintext)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return armorMessage(t, message.Bytes())
}

func symmetricEncryptedSignedMessage(t *testing.T, entity *openpgp.Entity, passphrase []byte) string {
	t.Helper()

	config := &packet.Config{DefaultCipher: packet.CipherAES128}
	message := bytes.NewBuffer(nil)
	sessionKey, err := packet.SerializeSymmetricKeyEncrypted(message, passphrase, config)
	require.NoError(t, err)
	encryptedWriter, err := packet.SerializeSymmetricallyEncrypted(message, packet.CipherAES128, false,
		packet.CipherSuite{Cipher: packet.CipherAES128}, sessionKey, config)
	require.NoError(t, err)
	signedWriter, err := openpgp.Sign(encryptedWriter, entity, nil, nil)
	require.NoError(t, err)
	_, err = signedWriter.Write([]byte("synthetic-user\n"))
	require.NoError(t, err)
	require.NoError(t, signedWriter.Close())
	require.NoError(t, encryptedWriter.Close())
	return armorMessage(t, message.Bytes())
}

func unauthenticatedSymmetricMessage(t *testing.T, passphrase []byte) string {
	t.Helper()

	config := &packet.Config{DefaultCipher: packet.CipherAES128}
	keyPackets := bytes.NewBuffer(nil)
	sessionKey, err := packet.SerializeSymmetricKeyEncrypted(keyPackets, passphrase, config)
	require.NoError(t, err)

	literalBuffer := bytes.NewBuffer(nil)
	literalWriter, err := packet.SerializeLiteral(nopWriteCloser{literalBuffer}, false, "", 0)
	require.NoError(t, err)
	_, err = literalWriter.Write([]byte("synthetic-user\n"))
	require.NoError(t, err)
	require.NoError(t, literalWriter.Close())

	block, err := aes.NewCipher(sessionKey)
	require.NoError(t, err)
	iv := make([]byte, block.BlockSize())
	_, err = rand.Read(iv)
	require.NoError(t, err)
	stream, prefix := packet.NewOCFBEncrypter(block, iv, packet.OCFBResync)
	encryptedLiteral := make([]byte, literalBuffer.Len())
	stream.XORKeyStream(encryptedLiteral, literalBuffer.Bytes())

	encryptedBody := append(prefix, encryptedLiteral...)
	require.Less(t, len(encryptedBody), 192)
	message := append(keyPackets.Bytes(), 0xc9, byte(len(encryptedBody)))
	message = append(message, encryptedBody...)
	return armorMessage(t, message)
}

func aeadSymmetricMessage(t *testing.T, passphrase []byte) string {
	t.Helper()

	encoder, message := newArmorEncoder(t)
	config := &packet.Config{
		DefaultCipher: packet.CipherAES128,
		AEADConfig:    &packet.AEADConfig{},
	}
	writer, err := openpgp.SymmetricallyEncrypt(encoder, passphrase, nil, config)
	require.NoError(t, err)
	_, err = writer.Write([]byte("synthetic-user\n"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, encoder.Close())
	return message.String()
}

func argon2S2KMessage(t *testing.T) string {
	t.Helper()

	contents := []byte{4, byte(packet.CipherAES128), 4}
	contents = append(contents, make([]byte, 16)...)
	contents = append(contents, 1, 1, 24)
	require.Less(t, len(contents), 192)

	message := []byte{0xc3, byte(len(contents))}
	message = append(message, contents...)
	return armorMessage(t, message)
}

func markerPrefixedCurrentFixture(t *testing.T) string {
	t.Helper()

	fixture, err := os.ReadFile("testdata/openpgp/current-trimmed.txt")
	require.NoError(t, err)
	message := strings.ReplaceAll(string(fixture), wmcoMarker, "\n")
	if !strings.HasPrefix(message, startTag) {
		message = startTag + "\n\n" + message + "\n" + endTag
	}

	block, err := armor.Decode(strings.NewReader(message))
	require.NoError(t, err)
	body, err := io.ReadAll(block.Body)
	require.NoError(t, err)

	prefixed := bytes.NewBuffer(nil)
	require.NoError(t, packet.SerializeMarker(prefixed))
	_, err = prefixed.Write(body)
	require.NoError(t, err)
	return armorMessage(t, prefixed.Bytes())
}

func readCurrentFixture(t *testing.T) string {
	t.Helper()

	fixture, err := os.ReadFile("testdata/openpgp/current-trimmed.txt")
	require.NoError(t, err)
	return string(fixture)
}

func removeArmorChecksum(t *testing.T, annotation string) string {
	t.Helper()

	lines := strings.Split(strings.ReplaceAll(annotation, wmcoMarker, "\n"), "\n")
	for i, line := range lines {
		if len(line) == 5 && line[0] == '=' {
			return strings.Join(append(lines[:i], lines[i+1:]...), "\n")
		}
	}
	require.FailNow(t, "fixture does not contain an armor checksum")
	return ""
}

func tamperArmorChecksum(t *testing.T, annotation string) string {
	t.Helper()

	lines := strings.Split(strings.ReplaceAll(annotation, wmcoMarker, "\n"), "\n")
	for i, line := range lines {
		if len(line) == 5 && line[0] == '=' {
			lines[i] = "=AAAA"
			return strings.Join(lines, "\n")
		}
	}
	require.FailNow(t, "fixture does not contain an armor checksum")
	return ""
}

func duplicateArmorChecksum(t *testing.T, annotation string, invalidFirst bool) string {
	t.Helper()

	lines := strings.Split(strings.ReplaceAll(annotation, wmcoMarker, "\n"), "\n")
	duplicated := make([]string, 0, len(lines)+1)
	inserted := invalidFirst
	for _, line := range lines {
		if inserted && len(line) == 5 && line[0] == '=' {
			duplicated = append(duplicated, "=BBBB")
			inserted = false
		}
		duplicated = append(duplicated, line)
		if !invalidFirst && len(line) == 5 && line[0] == '=' {
			duplicated = append(duplicated, "=BBBB")
		}
	}
	require.False(t, inserted, "fixture does not contain an armor checksum")
	return strings.Join(duplicated, "\n")
}

func armorMessage(t *testing.T, message []byte) string {
	t.Helper()

	encoder, buffer := newArmorEncoder(t)
	_, err := encoder.Write(message)
	require.NoError(t, err)
	require.NoError(t, encoder.Close())
	return buffer.String()
}

func newArmorEncoder(t *testing.T) (io.WriteCloser, *bytes.Buffer) {
	t.Helper()

	buffer := bytes.NewBuffer(nil)
	encoder, err := armor.Encode(buffer, tag, nil)
	require.NoError(t, err)
	return encoder, buffer
}

func mutateCurrentFixture(t *testing.T, mutate func([]byte) []byte) string {
	t.Helper()

	fixture, err := os.ReadFile("testdata/openpgp/current-trimmed.txt")
	require.NoError(t, err)
	message := strings.ReplaceAll(string(fixture), wmcoMarker, "\n")
	if !strings.HasPrefix(message, startTag) {
		message = startTag + "\n\n" + message + "\n" + endTag
	}

	block, err := armor.Decode(strings.NewReader(message))
	require.NoError(t, err)
	body, err := io.ReadAll(block.Body)
	require.NoError(t, err)
	return armorMessage(t, mutate(body))
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

type failingCloseReader struct{}

func (failingCloseReader) Read(_ []byte) (int, error) { return 0, io.EOF }

func (failingCloseReader) Close() error { return fmt.Errorf("synthetic close failure") }
