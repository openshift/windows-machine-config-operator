package crypto

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

const (
	wmcoMarker = "<wmcoMarker>"
	tag        = "ENCRYPTED DATA"
	startTag   = "-----BEGIN " + tag + "-----"
	endTag     = "-----END " + tag + "-----"

	maxPlaintextSize           = 4096
	maxCiphertextSize          = 1 << 20
	maxDecompressedMessageSize = 1 << 20
)

// EncryptToJSONString returns the encrypted JSON text value of the given string
func EncryptToJSONString(plaintext string, key []byte) (string, error) {
	encryptedData, err := encrypt(plaintext, key)
	if err != nil {
		return "", err
	}
	// Make encrypted string compatible as JSON Patch request body. Encryption introduces line breaks to the data,
	// so the newline characters are marked with text placeholder in order to be easily reversed during decryption
	return strings.Replace(encryptedData, "\n", wmcoMarker, -1), nil
}

// DecryptFromJSONString returns the plaintext string value of encrypted JSON text
func DecryptFromJSONString(encryptedData string, key []byte) (string, error) {
	// Convert data from JSON compatible representation to string value
	encryptedData = strings.Replace(encryptedData, wmcoMarker, "\n", -1)
	return decrypt(encryptedData, key)
}

// encrypt creates an encrypted block of text from a plaintext message using the given key
func encrypt(plaintext string, key []byte) (string, error) {
	if key == nil {
		return "", fmt.Errorf("encryption passphrase cannot be nil")
	}

	// Prepare PGP block with a wrapper tag around the encrypted data
	msgBuffer := bytes.NewBuffer(nil)
	encoder, err := armor.Encode(msgBuffer, tag, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create armor block with tag %s: %w", tag, err)
	}

	// Preserve the RFC 4880-compatible profile used by historical WMCO
	// annotations: symmetric encryption, AES-128, S2K defaults, MDC, and no AEAD.
	writer, err := openpgp.SymmetricallyEncrypt(encoder, key, nil,
		&packet.Config{DefaultCipher: packet.CipherAES128})
	if err != nil {
		return "", fmt.Errorf("failure during encryption: %w", err)
	}
	_, err = writer.Write([]byte(plaintext))
	if err != nil {
		// Prevent leak in case of stream failure
		encoder.Close()
		return "", err
	}
	// Both writers must be closed before reading the bytes written to the buffer.
	if err := writer.Close(); err != nil {
		_ = encoder.Close()
		return "", fmt.Errorf("failed to finish encryption: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return "", fmt.Errorf("failed to close armor block: %w", err)
	}

	// Remove unnecessary characters and trim new lines before storing as
	// part of node Annotations username.
	encryptedStr := string(msgBuffer.Bytes())
	encryptedStr = strings.TrimPrefix(encryptedStr, startTag)
	encryptedStr = strings.TrimSuffix(encryptedStr, endTag)
	encryptedStr = strings.Trim(encryptedStr, "\n")
	return encryptedStr, nil
}

// decrypt converts encrypted contents to plaintext using the given key as a passphrase
func decrypt(encrypted string, key []byte) (string, error) {
	if key == nil {
		return "", fmt.Errorf("decryption passphrase cannot be empty")
	}
	// As we trim and remove unnecessary characters during encrypt call, we need to
	// insert them back to encrypted string to get original value.
	// 1. add start tag 2. add new lines 3.encrypted string 4. add new line 5. add end tag
	// For more details : https://tools.ietf.org/id/draft-ietf-openpgp-rfc4880bis-06.html#cleartext-signature-framework
	// for upgrade case, we might still get old format string. if so we can skip below insert logic
	if !strings.HasPrefix(encrypted, startTag) {
		encrypted = startTag + "\n\n" + encrypted + "\n" + endTag
	}

	// Unwrap encoded block holding the message content
	msgBuffer := bytes.NewBuffer([]byte(encrypted))
	armorBlock, err := armor.Decode(msgBuffer)
	if err != nil {
		return "", fmt.Errorf("unable to process encrypted data: %w", err)
	}
	if armorBlock.Type != tag {
		return "", fmt.Errorf("unexpected armor block type %s", armorBlock.Type)
	}

	ciphertext, err := io.ReadAll(io.LimitReader(armorBlock.Body, maxCiphertextSize+1))
	if err != nil {
		return "", fmt.Errorf("unable to read encrypted data: %w", err)
	}
	if len(ciphertext) > maxCiphertextSize {
		return "", fmt.Errorf("encrypted data exceeds %d bytes", maxCiphertextSize)
	}

	message, err := readMessage(ciphertext, key)
	if err != nil {
		return "", err
	}

	limitedBody := io.LimitReader(message.UnverifiedBody, maxPlaintextSize+1)
	plainTextBytes, readErr := io.ReadAll(limitedBody)
	closeErr := closeBody(message.UnverifiedBody)
	if err := errors.Join(readErr, closeErr); err != nil {
		return "", fmt.Errorf("unable to parse decrypted data into a readable value: %w", err)
	}
	if len(plainTextBytes) > maxPlaintextSize {
		return "", fmt.Errorf("decrypted data exceeds %d bytes", maxPlaintextSize)
	}
	return string(plainTextBytes), nil
}

// readMessage attempts to read symmetrically encrypted data from the given reader
func readMessage(ciphertext []byte, key []byte) (*openpgp.MessageDetails, error) {
	if err := validateOpenPGPProfile(ciphertext); err != nil {
		return nil, err
	}

	// Flag needed to signal if the key has already been used and failed, else "function will be called again, forever"
	// documentation: https://pkg.go.dev/github.com/ProtonMail/go-crypto/openpgp#PromptFunction
	attempted := false
	promptFunction := func(keys []openpgp.Key, symmetric bool) ([]byte, error) {
		if !symmetric {
			return nil, fmt.Errorf("message is not symmetrically encrypted")
		}
		if attempted {
			return nil, fmt.Errorf("invalid passphrase supplied")
		}
		attempted = true
		return key, nil
	}
	decompressionLimit := int64(maxDecompressedMessageSize)
	message, err := openpgp.ReadMessage(bytes.NewReader(ciphertext), nil, promptFunction,
		&packet.Config{MaxDecompressedMessageSize: &decompressionLimit})
	if err != nil {
		return nil, fmt.Errorf("unable to decrypt message using given key: %w", err)
	}
	if !message.IsEncrypted || !message.IsSymmetricallyEncrypted {
		return nil, fmt.Errorf("message is not symmetrically encrypted")
	}
	if message.IsSigned {
		return nil, fmt.Errorf("encrypted and signed messages are unsupported")
	}
	return message, nil
}

// validateOpenPGPProfile rejects packet families outside the historical WMCO
// annotation profile before attempting passphrase decryption.
func validateOpenPGPProfile(ciphertext []byte) error {
	packets := packet.NewReader(bytes.NewReader(ciphertext))
	for {
		p, err := packets.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("unable to parse encrypted data: %w", err)
		}

		switch p := p.(type) {
		case *packet.SymmetricallyEncrypted:
			if !p.IntegrityProtected {
				return fmt.Errorf("message is not integrity protected")
			}
			if p.Version != 1 {
				return fmt.Errorf("unsupported symmetric encryption packet version %d", p.Version)
			}
			return nil
		case *packet.AEADEncrypted:
			return fmt.Errorf("AEAD encrypted messages are unsupported")
		}
	}
}

// closeBody closes readers that expose a Close method and returns any error.
func closeBody(reader io.Reader) error {
	if closer, ok := reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
