package utils

import (
	"crypto/tls"
	"fmt"
	"slices"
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

var (
	processTLSMu     sync.RWMutex
	processTLSConfig processTLSPolicy
)

// tls13CiphersIgnoredWarning is returned when cipher suites are given with a TLS 1.3 minimum version.
const tls13CiphersIgnoredWarning = "TLS ciphers have no effect when min version is VersionTLS13 or higher; ignoring"

// parse validates the settings and converts them into a policy plus warnings.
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

// BuildTLSConfig converts the settings into a *tls.Config. It returns a nil config when nothing is configured.
func (t TLSSettings) BuildTLSConfig() (*tls.Config, []string, error) {
	policy, warnings, err := t.parse()
	if err != nil {
		return nil, nil, err
	}
	if policy.empty() {
		return nil, warnings, nil
	}
	cfg := &tls.Config{ //nolint:gosec // MinVersion is set below when configured
		CipherSuites:     slices.Clone(policy.cipherSuites),
		CurvePreferences: slices.Clone(policy.curvePreferences),
	}
	switch policy.minVersion {
	case tls.VersionTLS12:
		cfg.MinVersion = tls.VersionTLS12
	case tls.VersionTLS13:
		cfg.MinVersion = tls.VersionTLS13
	}
	return cfg, warnings, nil
}

// SetProcessTLSSettings installs the process-wide TLS policy. On error the previous policy is kept.
// Empty settings clear the policy.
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

// ApplyProcessTLSConfig applies the process-wide TLS policy to dst, touching only configured fields.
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

// TLSVersionName returns the Kubernetes name of a TLS version constant, or "unknown (<n>)".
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
		return fmt.Sprintf("unknown (%d)", version)
	}
}

// ParseTLSVersion parses a Kubernetes TLS version name. "" yields 0 (Go default). Versions below TLS 1.2
// are rejected.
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

// ParseTLSCiphers parses cipher suite names, rejecting insecure suites and TLS 1.3 suites (which Go does not
// allow configuring). IDs are returned in input order.
func ParseTLSCiphers(cipherNames []string) ([]uint16, error) {
	ids, err := cliflag.TLSCipherSuites(cipherNames)
	if err != nil {
		return nil, fmt.Errorf("parse TLS cipher suites: %w", err)
	}
	if ids == nil {
		return nil, nil
	}

	insecure := map[uint16]struct{}{}
	for _, s := range tls.InsecureCipherSuites() {
		insecure[s.ID] = struct{}{}
	}
	for i, id := range ids {
		if _, ok := insecure[id]; ok {
			return nil, fmt.Errorf("insecure cipher suite %q cannot be configured", cipherNames[i])
		}
	}

	tls13Only := map[uint16]struct{}{}
	for _, s := range tls.CipherSuites() {
		configurable := false
		for _, v := range s.SupportedVersions {
			if v <= tls.VersionTLS12 {
				configurable = true
				break
			}
		}
		if !configurable {
			tls13Only[s.ID] = struct{}{}
		}
	}
	for i, id := range ids {
		if _, ok := tls13Only[id]; ok {
			return nil, fmt.Errorf("TLS 1.3 cipher suites are not configurable in Go: %q", cipherNames[i])
		}
	}

	return ids, nil
}

// ConfigurableTLSCipherNames returns the preferred cipher suite names that ParseTLSCiphers accepts.
func ConfigurableTLSCipherNames() []string {
	var names []string
	for _, name := range cliflag.PreferredTLSCipherNames() {
		if _, err := ParseTLSCiphers([]string{name}); err == nil {
			names = append(names, name)
		}
	}
	return names
}

// ParseTLSCurvePreferences parses numeric crypto/tls CurveID values.
func ParseTLSCurvePreferences(curveIDs []int32) ([]tls.CurveID, error) {
	curves, err := cliflag.TLSCurvePreferences(curveIDs)
	if err != nil {
		return nil, fmt.Errorf("parse TLS curve preferences: %w", err)
	}
	return curves, nil
}

// ValidateTLSConfig checks that every known cipher suite can be negotiated at some version between
// minVersion (TLS 1.2 when 0) and TLS 1.2. Unknown IDs are ignored.
func ValidateTLSConfig(minVersion uint16, cipherSuites []uint16) error {
	if len(cipherSuites) == 0 {
		return nil
	}
	if minVersion == 0 {
		minVersion = tls.VersionTLS12
	}

	known := map[uint16]*tls.CipherSuite{}
	for _, s := range tls.CipherSuites() {
		known[s.ID] = s
	}
	for _, s := range tls.InsecureCipherSuites() {
		known[s.ID] = s
	}

	for _, id := range cipherSuites {
		suite, ok := known[id]
		if !ok {
			continue
		}
		supported := false
		for _, v := range suite.SupportedVersions {
			if v >= minVersion && v <= tls.VersionTLS12 {
				supported = true
				break
			}
		}
		if !supported {
			return fmt.Errorf("cipher suite %s is not supported for minimum TLS version %s", suite.Name, TLSVersionName(minVersion))
		}
	}
	return nil
}
