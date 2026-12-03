package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.temporal.io/proxy/pkg/crypto"
	"go.temporal.io/proxy/pkg/validation"
)

// ExtensionKeyScheme addresses a key served by a configured extension server,
// as "extension://<server>/<key>". The host names an entry in ExtensionServers;
// the key is a proxy-side identifier distinguishing several keys hosted by one
// server, and is never sent to the server, which selects keys by namespace when
// wrapping and reads the key back out of its own ciphertext when unwrapping.
const ExtensionKeyScheme = "extension"

// validKeySchemes is every scheme crypto opens by default plus the extension
// scheme this proxy resolves itself. DefaultSchemes returns a fresh slice per
// call, so appending to it here is safe.
var validKeySchemes = append(crypto.DefaultSchemes(), ExtensionKeyScheme)

// ReplicationKeyNamespace is the vault namespace the replication key policy is
// registered under, and the one admin traffic is sealed for. Admin messages do
// not name their namespace, so they cannot be sealed per namespace. When no
// replication policy is configured nothing is registered under this name and
// the vault seals with the default key instead. No override may use it.
const ReplicationKeyNamespace = "$replication"

// The encryption.namespaceBinding values, in rollout order. See
// [crypto.BindingMode] for what each one seals and opens.
const (
	NamespaceBindingOff        NamespaceBinding = "off"
	NamespaceBindingPermissive NamespaceBinding = "permissive"
	NamespaceBindingStrict     NamespaceBinding = "strict"
)

// namespaceBindings lists the valid values in rollout order, for error messages.
var namespaceBindings = []NamespaceBinding{NamespaceBindingOff, NamespaceBindingPermissive, NamespaceBindingStrict}

type (
	// NamespaceBinding is the encryption.namespaceBinding setting: "off",
	// "permissive", or "strict".
	NamespaceBinding string

	// EncryptionConfig configures envelope encryption of the payloads crossing
	// the connection: workflow and operator calls, sealed per namespace, and
	// admin calls including replication streams, sealed under Replication.
	// Eligible payloads leaving for the peer are sealed and previously sealed
	// payloads arriving from it are opened. With Failures, sealing covers the
	// message and stack trace as well. The built-in temporal-system namespace
	// is exempt from sealing and failure encoding. Its previously sealed
	// payloads can still be opened.
	//
	// Payloads are sealed with a data encryption key (DEK), which is itself
	// wrapped by a key encryption key (KEK) held in a cloud KMS or an extension
	// server. Default, Replication, and Overrides are validated whether or not
	// Enabled is set, so a broken policy gets reported before someone switches
	// it on.
	//
	// With SystemWorkflows, runs on the server's reserved per-namespace task
	// queues outside temporal-system keep what the peer needs after handover
	// readable. The remaining payloads on those runs are sealed whole.
	// Readable fields include the payloads of the server message types the
	// proxy lists, SDK marker details,
	// activity results and heartbeat details, the input of the signals the
	// server sends its own runs (sync-validation-status), and the memo keys
	// the server writes and reads itself (ScheduleInfo, batch_operation_*,
	// WorkerDeploymentMemo). Customer payloads nested inside the readable ones,
	// such as the input of the workflow a schedule starts, stay sealed, and so
	// do customer failures nested inside them when Failures is set, and their
	// own failures' text. Other memo keys are customer data and are sealed.
	// Each payload sealed whole is counted in
	// enc_system_payloads_sealed_total, by reason: unlisted_type,
	// unlisted_position, or undecodable for a listed type the proxy cannot
	// decode. A server upgrade that adds a
	// system workflow type makes that workflow fail on the peer after a
	// handover until the proxy lists it. Search attributes stay readable, as
	// for every run, and so do the details of a serverless compute provider or
	// scaler in a worker deployment's compute config, which the server reads.
	// SystemWorkflows also opens nested payloads sealed by an older proxy in
	// temporal-system.
	// Telling those runs apart takes the admin service's
	// GetWorkflowExecutionRawHistoryV2, which reads a run's started event and is
	// one of the few calls a namespace in handover still answers, and
	// DescribeNamespace when a run's namespace has to be looked up. Both go to
	// the local cluster with the credentials the proxy uses there, the same as
	// namespace resolution, so with SystemWorkflows on those credentials must
	// allow both. When opening and the local raw history lookup fails, the
	// proxy asks the sender for the first history batch. The peer connection
	// must allow GetWorkflowExecutionRawHistoryV2. The sender's answer is
	// cached only for opening. If both clusters report that the run is
	// missing, the proxy uses ordinary decryption and lets the target handle
	// the task. Other failures on both lookups fail the message. When
	// local.credentials.identity is "proxy" or "strip", the proxy checks
	// local permissions at startup and refuses to start if either call is denied.
	// Under "default" the caller's credentials are forwarded, which do not exist
	// at startup, so nothing is checked. CHASM (V2) schedules are not supported
	// yet. An older proxy, or one with SystemWorkflows off, cannot open the
	// nested payloads sealed inside system payloads, so turn it on for the
	// receiving proxy before the sending one, and once system runs have
	// replicated, don't roll the receiving proxy back or turn it off there. The
	// server protos the proxy is built with must be at least as new as the
	// servers on both sides: a system payload with fields or types the proxy
	// does not know is sealed whole, counted as undecodable, so a run whose
	// worker reads it fails on the peer after a handover, and when opening it
	// is passed to the local cluster unopened, counted in
	// enc_nested_open_skipped_total. A listed type an older server wrote with
	// fields since removed is sealed whole the same way. That
	// counter also counts payloads the peer sealed whole for being unlisted,
	// since opening runs the nested visit over what it just opened, so a rise
	// there alongside enc_system_payloads_sealed_total on the peer is expected.
	EncryptionConfig struct {
		// Seal payloads leaving for the peer, which requires Default to be set.
		// The built-in temporal-system namespace is exempt from sealing.
		// Opening does not depend on it: with Enabled off but Default still set,
		// nothing new is sealed while payloads sealed earlier still open
		Enabled bool `yaml:"enabled"`
		// Seal the message and stack trace of failures crossing to the peer too,
		// by moving them into the failure's encoded attributes the way the Temporal
		// SDK's EncodeCommonAttributes does. Requires Enabled. The peer's proxy
		// must restore them, so upgrade it first: one that does not leaves the
		// "Encoded failure" placeholder in place of the message
		Failures bool `yaml:"failures,omitempty"`
		// Preserve server-readable payloads in system workflows outside
		// temporal-system. Requires Default. With SystemWorkflows off, eligible
		// workflows use ordinary sealing without a run lookup. Opening can also
		// use this setting to read nested payloads sealed by older peers, so turn
		// it on for the receiving proxy first.
		SystemWorkflows bool `yaml:"systemWorkflows,omitempty"`
		// How sealed payloads are bound to their namespace through AES-GCM additional
		// data: "off", "permissive", or "strict". Required whenever Default is set,
		// because the right mode depends on whether payloads sealed without a binding
		// exist. The label is the namespace's name on the peer, after
		// namespaceTranslation, which must match what a temporal-proxy in front of the
		// peer derives for the same namespace. Admin traffic, replication included,
		// is bound the same way, by the namespace of the task or request carrying
		// each payload, while still sealed under the replication key. Tasks name
		// their namespace by ID, which the local cluster resolves through
		// DescribeNamespace, so the credentials used for the local cluster must
		// allow it. An ID that does not resolve is counted in
		// enc_unresolved_namespaces_total; under "permissive" it falls back to the
		// replication key's name, and under "strict" the message fails and the peer
		// is told so. Roll out like temporal-proxy: "off" until every proxy holding
		// the keys is upgraded, then "permissive", then "strict" once no unbound or
		// mismatched opens, and no unresolved namespaces, have been counted for
		// longer than retention. Nexus payloads
		// that cross namespaces, and child workflows started in another namespace,
		// are not exempt, so deployments relying on them stay on "permissive".
		// Calls that name no namespace, such as Nexus endpoint management, are
		// bound to the empty namespace, as temporal-proxy does
		NamespaceBinding NamespaceBinding `yaml:"namespaceBinding"`
		// Maximum number of unwrapped DEKs to hold in memory, or 0 to disable caching
		CacheSize int `yaml:"cacheSize"`
		// Key policy for namespaces with no entry in Overrides. Setting it is what
		// gives the proxy keys to open with, so its KEKs are opened at startup
		// whether or not Enabled is set; remove it to stop touching the KMS
		Default *KeyPolicy `yaml:"default"`
		// Per-namespace key policies, keyed by namespace name, replacing Default
		Overrides map[string]KeyPolicy `yaml:"overrides,omitempty"`
		// Key policy for admin service traffic, which carries replication. Admin
		// messages do not name their namespace, so they are sealed under this one
		// policy rather than per namespace. Unset, admin traffic is sealed under
		// Default
		Replication *KeyPolicy `yaml:"replication,omitempty"`
		// Let data the proxy cannot seal cross to the peer unsealed: HSM and CHASM
		// state, serialized tasks and the like, which the receiving server decodes
		// itself. Off, an admin call or replication stream carrying such data fails
		// rather than leaking it
		AllowOpaquePlaintext bool `yaml:"allowOpaquePlaintext,omitempty"`
		// Payload encodings the customer's own codec has already encrypted, which
		// are passed through rather than sealed again. Our own sealed payloads are
		// always passed through and need not be listed. List only encodings that
		// encrypt: a compression codec's would reach the peer readable
		AlreadySealedEncodings []string `yaml:"alreadySealedEncodings,omitempty"`
	}

	// KeyPolicy names the KEK that wraps a namespace's DEKs and sets how often
	// those DEKs rotate. It mirrors crypto.KeyConfig, including its bounds.
	KeyPolicy struct {
		// KMS URI of the key that wraps new DEKs, e.g. awskms://alias/my-key.
		// The scheme picks the provider: awskms, azurekeyvault, gcpkms, or testing
		URI string `yaml:"uri"`
		// Extra key URIs accepted when unwrapping, never chosen for new DEKs.
		// Retired keys belong here so payloads sealed with them stay readable
		DecryptURIs []string `yaml:"decryptURIs,omitempty"`
		// How long a DEK may be used before it has to rotate; must be positive
		Duration time.Duration `yaml:"duration"`
		// How far ahead of Duration to rotate a DEK; must fall in [0, Duration)
		RenewBefore time.Duration `yaml:"renewBefore"`
	}
)

func (e *EncryptionConfig) Validate() error {
	rules := []validation.Rule{
		validation.Field("cacheSize", e.CacheSize, validation.GTE(0)),
		validation.Field("failures", e.Failures, func(on bool) error {
			switch {
			case on && !e.Enabled:
				return errors.New("requires encryption to be enabled")
			case on && slices.Contains(e.AlreadySealedEncodings, "json/plain"):
				return errors.New(`cannot be used with "json/plain" in alreadySealedEncodings, which would send encoded failures unsealed`)
			}

			return nil
		}),
		validation.Field("systemWorkflows", e.SystemWorkflows, func(on bool) error {
			if on && e.Default == nil {
				return errors.New("requires keys to be configured in default")
			}

			return nil
		}),
		validation.Field("namespaceBinding", e.NamespaceBinding, func(b NamespaceBinding) error {
			switch {
			case b == "" && e.Default != nil:
				return errors.New(`is required when keys are configured: set "off", "permissive", or "strict"; start with "off" and follow the rollout steps in the namespaceBinding docs`)
			case b != "" && !slices.Contains(namespaceBindings, b):
				return fmt.Errorf("unknown value %q, valid values: [%s]", b, joinBindings())
			}

			return nil
		}),
		validation.WhenRules(
			func() bool { return e.Enabled },
			validation.Field("default", e.Default, validation.Required[*KeyPolicy]()),
		),
		validation.WhenNested(func() bool { return e.Default != nil }, "default", e.Default),
		validation.WhenNested(func() bool { return e.Replication != nil }, "replication", e.Replication),
	}

	// Sort the namespace keys so error ordering is deterministic across runs.
	for _, ns := range slices.Sorted(maps.Keys(e.Overrides)) {
		policy := e.Overrides[ns]
		subject := fmt.Sprintf("overrides[%s]", ns)
		rules = append(rules,
			validation.Field(subject, ns, validation.Required[string]()),
			validation.Field(subject, ns, notReservedNamespace()),
			validation.Nested(subject, &policy),
		)
	}

	for i, enc := range e.AlreadySealedEncodings {
		rules = append(rules,
			validation.Field(fmt.Sprintf("alreadySealedEncodings[%d]", i), enc, validation.Required[string]()))
	}

	return validation.Validate("", rules...)
}

func (p *KeyPolicy) Validate() error {
	var zd time.Duration

	return validation.Validate(
		"",
		validation.Field("uri", p.URI, validKeyURI()),
		validation.Children("decryptURIs", p.DecryptURIs, validKeyURIRef()),
		validation.Field("duration", p.Duration, validation.GT(zd)),
		validation.Field("renewBefore", p.RenewBefore, validation.GTE(zd), validation.LT(p.Duration)),
	)
}

func validKeyURI() validation.Check[string] {
	return func(raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("is not a valid URI: %w", err)
		}

		if !slices.ContainsFunc(validKeySchemes, func(s string) bool {
			return strings.EqualFold(s, u.Scheme)
		}) {
			return fmt.Errorf(
				"invalid key URI: %s, valid schemes: [%s]",
				raw,
				strings.Join(validKeySchemes, ","),
			)
		}

		// An extension URI references a configured server by host, so a missing
		// one is checked here rather than by the referential rules: those report a
		// host matching no configured server, and an empty host gives them no name
		// to report.
		if strings.EqualFold(u.Scheme, ExtensionKeyScheme) && u.Host == "" {
			return fmt.Errorf("extension key URI must name an extension server: %s", raw)
		}

		return nil
	}
}

func validKeyURIRef() validation.Check[*string] {
	check := validKeyURI()
	return func(raw *string) error {
		return check(*raw)
	}
}

// referentialRules checks that every "extension://" key URI names a configured
// extension server, given the set of known names. Each failure is stamped with
// the referring policy's YAML path, so prefix is the path of the encryption
// block itself (e.g. "clusterConnections[0].encryption") and the rules extend it
// to "...encryption.default"/"uri", "...encryption.replication", or
// "...encryption.overrides[payments]".
//
// These rules live apart from Validate because they need the full set of
// extension server names, which only the top-level config knows. Keeping them
// out also keeps Validate structural, so vault.New can go on calling it without
// a server set to hand over.
//
// Matching is case-sensitive, matching the lookup the key factory does when it
// opens the key, so a name that validates is a name that resolves.
func (e *EncryptionConfig) referentialRules(prefix string, known map[string]struct{}) []validation.Rule {
	var rules []validation.Rule

	policy := func(subject string, p *KeyPolicy) {
		rules = append(rules, extensionRef(subject, "uri", p.URI, known))
		for i, uri := range p.DecryptURIs {
			rules = append(rules, extensionRef(subject, fmt.Sprintf("decryptURIs[%d]", i), uri, known))
		}
	}

	if e.Default != nil {
		policy(prefix+".default", e.Default)
	}

	if e.Replication != nil {
		policy(prefix+".replication", e.Replication)
	}

	// Sorted so error ordering is deterministic across runs, matching Validate.
	for _, ns := range slices.Sorted(maps.Keys(e.Overrides)) {
		p := e.Overrides[ns]
		policy(fmt.Sprintf("%s.overrides[%s]", prefix, ns), &p)
	}

	return rules
}

// extensionRef builds a Rule reporting an extension key URI whose host names no
// configured extension server. A URI with another scheme, an unparseable one, or
// one with no host at all yields nothing: the first is not a reference, and the
// other two are already reported by validKeyURI.
func extensionRef(subject, field, raw string, known map[string]struct{}) validation.Rule {
	return func() validation.Errors {
		u, err := url.Parse(raw)
		if err != nil || !strings.EqualFold(u.Scheme, ExtensionKeyScheme) || u.Host == "" {
			return nil
		}

		if _, ok := known[u.Host]; ok {
			return nil
		}

		return validation.Errors{{
			Subject: subject,
			Field:   field,
			Message: fmt.Sprintf("unknown extension server: %s", u.Host),
		}}
	}
}

// notReservedNamespace rejects [ReplicationKeyNamespace] as an override name.
// The vault keys the replication policy by that name, so an override of it
// would collide with, or silently replace, the replication key.
func notReservedNamespace() validation.Check[string] {
	return func(ns string) error {
		if ns == ReplicationKeyNamespace {
			return errors.New("is reserved for the replication key policy; set encryption.replication instead")
		}

		return nil
	}
}

// Mode maps b to the vault's binding mode. An empty or unknown value is an
// error rather than a quiet "off": Validate rejects both, so reaching here with
// one means validation was skipped.
func (b NamespaceBinding) Mode() (crypto.BindingMode, error) {
	switch b {
	case NamespaceBindingOff:
		return crypto.BindingOff, nil
	case NamespaceBindingPermissive:
		return crypto.BindingPermissive, nil
	case NamespaceBindingStrict:
		return crypto.BindingStrict, nil
	default:
		return 0, fmt.Errorf("unknown namespace binding %q, valid values: [%s]", b, joinBindings())
	}
}

func joinBindings() string {
	s := make([]string, len(namespaceBindings))
	for i, b := range namespaceBindings {
		s[i] = string(b)
	}

	return strings.Join(s, ",")
}
