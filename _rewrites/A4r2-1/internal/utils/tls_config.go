package utils

import (
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"

	cliflag "k8s.io/component-base/cli/flag"
)

// TLSSettings holds TLS policy knobs as given on the CLI. Empty fields mean Go defaults.
type TLSSettings struct {
	// MinVersion is a Kubernetes TLS version name (e.g. "VersionTLS12").
	MinVersion string
	// CipherSuites are cipher suite names.
	CipherSuites []string
	// CurvePreferences are numeric crypto/tls CurveID values.
	CurvePreferences []int32
}

// processTLSPolicy is the parsed process-wide TLS policy.
type processTLSPolicy struct {
	cipherSuites     []uint16
	curvePreferences []tls.CurveID
	minVersion       uint16
}

// empty reports whether the policy configures nothing.
func (p processTLSPolicy) empty() bool {
	return p.minVersion == 0 && len(p.cipherSuites) == 0 && len(p.curvePreferences) == 0
}

const tls13CiphersIgnoredWarning = "TLS ciphers have no effect when min version is VersionTLS13 or higher; ignoring"

var (
	processTLSMu     sync.RWMutex
	processTLSConfig processTLSPolicy
)

// TLSVersionName returns the Kubernetes name of a TLS version constant.
func TLSVersionName(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "VersionTLS10"
	case tls.VersionTLS11:
		return "VersionTLS11"
	case tls.VersionTLS12:
		return "VersionTLS12"
	case tls.VersionTLS13:
		return "VersionTLS13"
	default:
		return "unknown (" + strconv.FormatUint(uint64(version), 10) + ")"
	}
}

// ParseTLSVersion parses a Kubernetes TLS version name. The empty string yields 0 (Go default); versions
// below TLS 1.2 are rejected.
func ParseTLSVersion(version string) (uint16, error) {
	if version == "" {
		return 0, nil
	}
	v, err := cliflag.TLSVersion(version)
	if err != nil {
		return 0, fmt.Errorf("parse TLS version: %w", err)
	}
	if v < tls.VersionTLS12 {
		return 0, fmt.Errorf("unsupported TLS version %q (supported: VersionTLS12, VersionTLS13)", version)
	}
	return v, nil
}

// cipherSuiteByID looks a cipher suite up among the secure and insecure suites crypto/tls implements.
func cipherSuiteByID(id uint16) *tls.CipherSuite {
	for _, s := range tls.CipherSuites() {
		if s.ID == id {
			return s
		}
	}
	for _, s := range tls.InsecureCipherSuites() {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// isInsecureCipherID reports whether id is one of crypto/tls's insecure cipher suites.
func isInsecureCipherID(id uint16) bool {
	return slices.ContainsFunc(tls.InsecureCipherSuites(), func(s *tls.CipherSuite) bool { return s.ID == id })
}

// isTLS13OnlyCipherID reports whether id is a secure suite that supports no version up to TLS 1.2.
func isTLS13OnlyCipherID(id uint16) bool {
	for _, s := range tls.CipherSuites() {
		if s.ID != id {
			continue
		}
		return !slices.ContainsFunc(s.SupportedVersions, func(v uint16) bool { return v <= tls.VersionTLS12 })
	}
	return false
}

// ParseTLSCiphers parses cipher suite names into IDs (input order), rejecting insecure suites and TLS 1.3
// suites, which Go does not let callers configure.
func ParseTLSCiphers(cipherNames []string) ([]uint16, error) {
	ids, err := cliflag.TLSCipherSuites(cipherNames)
	if err != nil {
		return nil, fmt.Errorf("parse TLS cipher suites: %w", err)
	}
	for i, id := range ids {
		if isInsecureCipherID(id) {
			return nil, fmt.Errorf("insecure cipher suite %q cannot be configured", cipherNames[i])
		}
	}
	for i, id := range ids {
		if isTLS13OnlyCipherID(id) {
			return nil, fmt.Errorf("TLS 1.3 cipher suites are not configurable in Go: %q", cipherNames[i])
		}
	}
	return ids, nil
}

// ConfigurableTLSCipherNames returns the cipher suite names ParseTLSCiphers accepts.
func ConfigurableTLSCipherNames() []string {
	var names []string
	for _, name := range cliflag.PreferredTLSCipherNames() {
		if _, err := ParseTLSCiphers([]string{name}); err == nil {
			names = append(names, name)
		}
	}
	return names
}

// ParseTLSCurvePreferences parses numeric curve IDs.
func ParseTLSCurvePreferences(curveIDs []int32) ([]tls.CurveID, error) {
	curves, err := cliflag.TLSCurvePreferences(curveIDs)
	if err != nil {
		return nil, fmt.Errorf("parse TLS curve preferences: %w", err)
	}
	return curves, nil
}

// ValidateTLSConfig checks that every known cipher suite supports some TLS version between minVersion (0 means
// TLS 1.2) and TLS 1.2.
func ValidateTLSConfig(minVersion uint16, cipherSuites []uint16) error {
	if len(cipherSuites) == 0 {
		return nil
	}
	if minVersion == 0 {
		minVersion = tls.VersionTLS12
	}
	for _, id := range cipherSuites {
		suite := cipherSuiteByID(id)
		if suite == nil {
			continue
		}
		ok := slices.ContainsFunc(suite.SupportedVersions, func(v uint16) bool {
			return minVersion <= v && v <= tls.VersionTLS12
		})
		if !ok {
			return fmt.Errorf("cipher suite %s is not supported for minimum TLS version %s", suite.Name, TLSVersionName(minVersion))
		}
	}
	return nil
}

// parse converts the CLI settings into a policy and warnings.
func (t TLSSettings) parse() (processTLSPolicy, []string, error) {
	if t.MinVersion == "" && len(t.CipherSuites) == 0 && len(t.CurvePreferences) == 0 {
		return processTLSPolicy{}, nil, nil
	}

	var warnings []string

	minVersion, err := ParseTLSVersion(t.MinVersion)
	if err != nil {
		return processTLSPolicy{}, nil, fmt.Errorf("invalid TLS min version: %w", err)
	}

	ciphers, err := ParseTLSCiphers(t.CipherSuites)
	if err != nil {
		return processTLSPolicy{}, nil, fmt.Errorf("invalid TLS ciphers: %w", err)
	}
	if len(ciphers) > 0 && minVersion >= tls.VersionTLS13 {
		ciphers = nil
		warnings = append(warnings, tls13CiphersIgnoredWarning)
	}

	curves, err := ParseTLSCurvePreferences(t.CurvePreferences)
	if err != nil {
		return processTLSPolicy{}, nil, fmt.Errorf("invalid TLS curve preferences: %w", err)
	}

	if err := ValidateTLSConfig(minVersion, ciphers); err != nil {
		return processTLSPolicy{}, nil, err
	}

	return processTLSPolicy{
		cipherSuites:     ciphers,
		curvePreferences: curves,
		minVersion:       minVersion,
	}, warnings, nil
}

// BuildTLSConfig parses the settings into a *tls.Config. An empty policy yields a nil config.
func (t TLSSettings) BuildTLSConfig() (*tls.Config, []string, error) {
	policy, warnings, err := t.parse()
	if err != nil {
		return nil, nil, err
	}
	if policy.empty() {
		return nil, warnings, nil
	}
	cfg := &tls.Config{ //nolint:gosec // MinVersion is set below when configured; otherwise Go's default applies
		CipherSuites:     slices.Clone(policy.cipherSuites),
		CurvePreferences: slices.Clone(policy.curvePreferences),
	}
	if policy.minVersion == tls.VersionTLS12 || policy.minVersion == tls.VersionTLS13 {
		cfg.MinVersion = policy.minVersion
	}
	return cfg, warnings, nil
}

// SetProcessTLSSettings parses s and installs it as the process-wide TLS policy. On error the previous policy
// is kept. Empty settings clear the policy.
func SetProcessTLSSettings(s TLSSettings) ([]string, error) {
	policy, warnings, err := s.parse()
	if err != nil {
		return nil, err
	}
	processTLSMu.Lock()
	defer processTLSMu.Unlock()
	processTLSConfig = processTLSPolicy{
		cipherSuites:     slices.Clone(policy.cipherSuites),
		curvePreferences: slices.Clone(policy.curvePreferences),
		minVersion:       policy.minVersion,
	}
	return warnings, nil
}

// ResetProcessTLSSettingsForTest clears the process-wide TLS policy.
func ResetProcessTLSSettingsForTest() {
	processTLSMu.Lock()
	defer processTLSMu.Unlock()
	processTLSConfig = processTLSPolicy{}
}

// ApplyProcessTLSConfig applies the process-wide TLS policy to dst, touching only the configured fields.
func ApplyProcessTLSConfig(dst *tls.Config) {
	if dst == nil {
		return
	}
	processTLSMu.RLock()
	defer processTLSMu.RUnlock()
	if processTLSConfig.minVersion == tls.VersionTLS12 || processTLSConfig.minVersion == tls.VersionTLS13 {
		dst.MinVersion = processTLSConfig.minVersion
	}
	if len(processTLSConfig.cipherSuites) > 0 {
		dst.CipherSuites = slices.Clone(processTLSConfig.cipherSuites)
	}
	if len(processTLSConfig.curvePreferences) > 0 {
		dst.CurvePreferences = slices.Clone(processTLSConfig.curvePreferences)
	}
}

var errNoCertificates = errors.New("no certificates found")
