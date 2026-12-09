package payload

import (
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	config "github.com/openshift/api/config/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
	ctrl "sigs.k8s.io/controller-runtime"
)

// tls13Ciphers are TLS 1.3 cipher suites that Go always enables.
// They must not appear in the webconfig cipher_suites field because Go's
// crypto/tls ignores CipherSuites when MinVersion is TLS 1.3, and the
// exporter-toolkit follows the same behaviour.
var tls13Ciphers = map[string]bool{
	"TLS_AES_128_GCM_SHA256":       true,
	"TLS_AES_256_GCM_SHA384":       true,
	"TLS_CHACHA20_POLY1305_SHA256": true,
}

// weakCipherPatterns contains substrings that identify weak cipher suites in
// IANA naming conventions. Cipher suites whose IANA name contains any of these
// patterns are filtered out of the generated webconfig.
var weakCipherPatterns = []string{
	"3DES",
	"DES-CBC",
	"DES_CBC",
	"RC4",
	"BLOWFISH",
	"ECB",
	"MD5",
	"NULL",
}

// groupToCurve maps OpenShift TLSGroup identifiers to the Go tls.CurveID
// string names accepted by the exporter-toolkit webconfig.
//
// This map intentionally does NOT include X25519MLKEM768 or other
// post-quantum groups. The exporter-toolkit's webconfig parser maps curve
// name strings to Go's tls.CurveID values, and the pinned toolkit version
// does not recognize "X25519MLKEM768" as a valid name — passing it would
// cause the windows_exporter to reject the webconfig and crash-loop.
//
// This mirrors library-go's TLSGroupsToCurveIDs behaviour, which silently
// filters unrecognized groups and returns them to the caller for logging.
// The OpenShift API permits dropping unsupported groups: this is a
// compatibility constraint of the exporter runtime, not a security gap.
var groupToCurve = map[config.TLSGroup]string{
	config.TLSGroupX25519:    "X25519",
	config.TLSGroupSecP256r1: "CurveP256",
	config.TLSGroupSecP384r1: "CurveP384",
	config.TLSGroupSecP521r1: "CurveP521",
}

// webConfigCertFile is the Windows path to the TLS certificate used by windows-exporter.
// This path is under windows.TLSCertsPath (C:\k\tls\certs) but defined locally because
// importing pkg/windows from pkg/nodeconfig/payload would create a circular dependency.
const webConfigCertFile = `C:\\k\\tls\\certs\\tls.crt`

// webConfigKeyFile is the Windows path to the TLS private key used by windows-exporter.
// See webConfigCertFile for why this is not derived from windows.TLSCertsPath.
const webConfigKeyFile = `C:\\k\\tls\\certs\\tls.key`

// PopulateWindowsExporterWebConfig generates the windows-exporter webconfig
// YAML and writes it to the generated payload directory as a compressed .tar.gz
// file. When honorTLSProfile is true, the webconfig includes min_version,
// cipher_suites, and curve_preferences derived from the cluster TLS profile.
// The returned string slice contains any cipher suite names from the profile
// that could not be mapped to Go cipher suites.
//
// Live pickup of webconfig changes by a running windows-exporter relies on
// exporter-toolkit's GetConfigForClient callback, which re-reads the
// webconfig on every TLS handshake, rebuilding MinVersion, CipherSuites,
// and CurvePreferences from the file on disk. Pre-existing keep-alive
// connections retain the old TLS parameters until the client reconnects.
func PopulateWindowsExporterWebConfig(tlsProfileSpec config.TLSProfileSpec, honorTLSProfile bool) ([]string, error) {
	content, unsupported, err := GenerateWebConfig(tlsProfileSpec, honorTLSProfile)
	if err != nil {
		return unsupported, err
	}
	fileName := strings.TrimSuffix(filepath.Base(WindowsExporterWebConfigPath), ".tar.gz")
	compressedFile, err := os.Create(WindowsExporterWebConfigPath)
	if err != nil {
		return unsupported, fmt.Errorf("failed to create webconfig file: %w", err)
	}
	if err := createTarGzFile([]byte(content), fileName, compressedFile); err != nil {
		writeErr := fmt.Errorf("failed to write webconfig tar.gz: %w", err)
		if closeErr := compressedFile.Close(); closeErr != nil {
			return unsupported, errors.Join(writeErr, fmt.Errorf("failed to close webconfig file: %w", closeErr))
		}
		return unsupported, writeErr
	}
	if err := compressedFile.Close(); err != nil {
		return unsupported, fmt.Errorf("failed to close webconfig file: %w", err)
	}
	// Update the SHA only after the archive is fully written and closed,
	// ensuring the SHA reflects content that was successfully persisted.
	shaMap[fileName] = fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	return unsupported, nil
}

// GenerateWebConfig returns the windows-exporter webconfig YAML content and a
// list of cipher suite names that were not supported by Go (for logging).
func GenerateWebConfig(tlsProfileSpec config.TLSProfileSpec, honorTLSProfile bool) (string, []string, error) {
	if !honorTLSProfile {
		return generateBaseWebConfig(), nil, nil
	}

	minVersion := mapTLSVersion(tlsProfileSpec.MinTLSVersion)

	// Only map and include cipher_suites when min version is below TLS 1.3,
	// as Go's TLS 1.3 implementation does not allow configuring cipher suites.
	// Skipping the mapping entirely avoids misleading "unsupported ciphers"
	// log messages for ciphers that would be discarded anyway.
	var cipherSuites []string
	var unsupported []string
	includeCiphers := minVersion != "TLS13"
	if includeCiphers {
		cipherSuites, unsupported = mapCipherSuites(tlsProfileSpec.Ciphers)
		if len(tlsProfileSpec.Ciphers) > 0 && len(cipherSuites) == 0 {
			return "", unsupported, fmt.Errorf("TLS profile has no supported cipher suites for minimum version %s", minVersion)
		}
	}

	// Clamp effective minimum: the weak-cipher filter removes all cipher
	// suites negotiable below TLS 1.2 (DES/3DES, SHA-1 MAC, etc.), so
	// every surviving cipher requires TLS 1.2. While the API may specify
	// VersionTLS10 (e.g. the Old profile), emitting min_version: TLS10
	// would be misleading — the exporter cannot complete a TLS 1.0 or
	// 1.1 handshake with the surviving cipher set. Additionally, in FIPS
	// builds Go's crypto/tls enforces TLS 1.2 as the floor regardless.
	if includeCiphers && len(cipherSuites) > 0 && (minVersion == "TLS10" || minVersion == "TLS11") {
		ctrl.Log.WithName("webconfig").Info(
			"clamping effective min_version to TLS12: "+
				"all surviving ciphers require TLS 1.2+",
			"apiMinVersion", string(tlsProfileSpec.MinTLSVersion))
		minVersion = "TLS12"
	}

	curvePrefs, unsupportedGroups := mapCurvePreferences(tlsProfileSpec.Groups)
	unsupported = append(unsupported, unsupportedGroups...)

	if len(tlsProfileSpec.Groups) > 0 && len(curvePrefs) == 0 {
		return "", unsupported, fmt.Errorf("TLS profile has no supported curve preferences for minimum version %s", minVersion)
	}

	return generateFullWebConfig(minVersion, cipherSuites, curvePrefs, includeCiphers), unsupported, nil
}

// writeWebConfigHeader writes the common YAML header shared by both the base
// and full webconfig: the tls_server_config key plus cert_file and key_file.
func writeWebConfigHeader(b *strings.Builder) {
	b.WriteString("tls_server_config:\n")
	b.WriteString(fmt.Sprintf("  cert_file: %s\n", webConfigCertFile))
	b.WriteString(fmt.Sprintf("  key_file: %s\n", webConfigKeyFile))
}

// generateBaseWebConfig returns the webconfig YAML with only cert_file and key_file,
// which is the default when the cluster TLS profile is not honoured.
func generateBaseWebConfig() string {
	var b strings.Builder
	writeWebConfigHeader(&b)
	return b.String()
}

// generateFullWebConfig returns the webconfig YAML with TLS profile settings.
// HTTP/2 is unconditionally disabled because metrics scraping does not benefit
// from it, and HTTP/2 requires TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 in the
// cipher suite list (Go's net/http enforces this at startup). A Custom TLS
// profile that excludes this cipher would cause the exporter to fail on cold
// startup with "http2: TLSConfig.CipherSuites is missing an HTTP/2-required
// AES_128_GCM_SHA256 cipher", even though hot-reload works because HTTP/2 is
// already negotiated on pre-existing connections.
func generateFullWebConfig(minVersion string, cipherSuites, curvePrefs []string, includeCiphers bool) string {
	var b strings.Builder
	writeWebConfigHeader(&b)
	b.WriteString(fmt.Sprintf("  min_version: %s\n", minVersion))

	if includeCiphers && len(cipherSuites) > 0 {
		b.WriteString("  cipher_suites:\n")
		for _, cs := range cipherSuites {
			b.WriteString(fmt.Sprintf("    - %s\n", cs))
		}
	}

	if len(curvePrefs) > 0 {
		b.WriteString("  curve_preferences:\n")
		for _, cp := range curvePrefs {
			b.WriteString(fmt.Sprintf("    - %s\n", cp))
		}
	}

	writeHTTP2Disabled(&b)
	return b.String()
}

// writeHTTP2Disabled appends the http_server_config section that disables
// HTTP/2. This is a top-level webconfig key, at the same level as
// tls_server_config. See generateFullWebConfig for the rationale.
func writeHTTP2Disabled(b *strings.Builder) {
	b.WriteString("http_server_config:\n")
	b.WriteString("  http2: false\n")
}

// mapTLSVersion converts an OpenShift TLSProtocolVersion to the short form
// used by the Go crypto/tls package and the Prometheus exporter-toolkit
// webconfig (e.g. "VersionTLS12" -> "TLS12"). Returns "TLS12" for unknown
// values as a safe default.
//
// Validation is delegated to library-go's TLSVersion (not TLSVersionOrDie)
// because TLSVersionOrDie panics on unknown input and returns a uint16, not
// the string form required by the exporter-toolkit webconfig YAML. The short
// form is derived by trimming the "Version" prefix that all OpenShift API
// TLS version identifiers share.
//
// Note: In FIPS builds (X:strictfipsruntime), Go's crypto/tls enforces a
// minimum of TLS 1.2 regardless of the configured min_version value.
// Setting TLS10 or TLS11 here will not actually lower the TLS floor on the
// node.
func mapTLSVersion(v config.TLSProtocolVersion) string {
	// Validate via library-go's canonical TLS version registry.
	if _, err := libgocrypto.TLSVersion(string(v)); err != nil {
		ctrl.Log.WithName("webconfig").Info("unknown TLS version, defaulting to TLS12", "version", string(v))
		return "TLS12"
	}
	// Derive the short form: "VersionTLS12" → "TLS12".
	return strings.TrimPrefix(string(v), "Version")
}

// mapCipherSuites converts cipher names from the OpenShift TLS profile to
// IANA cipher suite names accepted by the windows-exporter webconfig.
// TLS 1.3 cipher suites are filtered out because Go enables them
// unconditionally. Weak cipher suites (DES/3DES, RC4, Blowfish, ECB, MD5,
// SHA-1) are also filtered out. Unsupported and weak cipher names are
// collected and returned separately for logging.
func mapCipherSuites(ciphers []string) ([]string, []string) {
	var result []string
	var unsupported []string
	for _, cipher := range ciphers {
		// Skip TLS 1.3 ciphers -- they are always enabled in Go
		if tls13Ciphers[cipher] {
			continue
		}

		// Determine the IANA name for the cipher
		var ianaName string

		// Try as Go/IANA name directly
		if _, err := libgocrypto.CipherSuite(cipher); err == nil {
			ianaName = cipher
		} else {
			// Try converting from OpenSSL name to IANA
			ianaCiphers := libgocrypto.OpenSSLToIANACipherSuites([]string{cipher})
			if len(ianaCiphers) == 1 {
				if _, err := libgocrypto.CipherSuite(ianaCiphers[0]); err == nil {
					ianaName = ianaCiphers[0]
				}
			}
		}

		if ianaName == "" {
			unsupported = append(unsupported, cipher)
			continue
		}

		// Filter ciphers not in tls.CipherSuites() (the secure set).
		// The exporter-toolkit only accepts names from that set —
		// any other name is rejected as "unknown cipher", causing
		// the windows_exporter to crash-loop.
		if !isSupportedCipher(ianaName) {
			unsupported = append(unsupported, cipher)
			continue
		}

		// Filter weak cipher suites (DES/3DES, RC4, Blowfish, ECB, MD5, SHA-1)
		if isWeakCipher(ianaName) {
			unsupported = append(unsupported, cipher)
			continue
		}

		result = append(result, ianaName)
	}
	return result, unsupported
}

// isWeakCipher returns true if the given IANA cipher suite name indicates a
// weak cryptographic algorithm: DES/3DES, RC4, Blowfish, ECB mode, MD5, or
// SHA-1 MAC. SHA-1 MAC ciphers are identified by names ending in "_SHA"
// (as opposed to "_SHA256" or "_SHA384"). Callers are expected to pass IANA
// names (the OpenSSL→IANA conversion happens in mapCipherSuites).
func isWeakCipher(name string) bool {
	upper := strings.ToUpper(name)
	for _, pattern := range weakCipherPatterns {
		if strings.Contains(upper, pattern) {
			return true
		}
	}
	// SHA-1 MAC: IANA names end with "_SHA" (not "_SHA256" or "_SHA384")
	if strings.HasSuffix(upper, "_SHA") {
		return true
	}
	return false
}

// isSupportedCipher returns true if the given IANA cipher suite name appears
// in tls.CipherSuites() (the secure set). Ciphers that only appear in
// tls.InsecureCipherSuites() are intentionally excluded because the
// exporter-toolkit validates cipher names against tls.CipherSuites() alone —
// any name not in that set is rejected as "unknown cipher", causing the
// windows_exporter to crash-loop regardless of FIPS mode.
func isSupportedCipher(ianaName string) bool {
	for _, cs := range tls.CipherSuites() {
		if cs.Name == ianaName {
			return true
		}
	}
	return false
}

// mapCurvePreferences converts OpenShift TLSGroup identifiers to the Go
// tls.CurveID string names accepted by the exporter-toolkit webconfig.
// Groups not present in the groupToCurve map (e.g. X25519MLKEM768) are
// collected and returned separately for logging. See the groupToCurve
// comment for why post-quantum groups are intentionally excluded.
func mapCurvePreferences(groups []config.TLSGroup) ([]string, []string) {
	var result []string
	var unsupported []string
	for _, g := range groups {
		if curveName, ok := groupToCurve[g]; ok {
			result = append(result, curveName)
		} else {
			unsupported = append(unsupported, string(g))
		}
	}
	return result, unsupported
}
