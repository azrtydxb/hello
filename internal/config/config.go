// Package config loads Hello service configuration from HELLO_* environment
// variables into typed structs and validates it before anything binds a port.
package config

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/azrtydxb/hello/internal/cluster"
	"github.com/azrtydxb/hello/internal/phonebook"
	"github.com/azrtydxb/hello/internal/safehttp"
	"github.com/azrtydxb/hello/internal/secret"
	"github.com/azrtydxb/hello/internal/telemetry"
	"github.com/jackc/pgx/v5"
)

// Common holds the settings every Hello service shares.
type Common struct {
	NodeID          string
	HTTPAddr        string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
	// DrainDelay is how long a node keeps serving with /readyz failing after
	// shutdown begins, so load balancers stop routing to it first.
	DrainDelay time.Duration
}

// Backup holds the backup tool settings.
type Backup struct {
	// Tmp is the staging directory for the dump and the archive
	// (HELLO_BACKUP_TMP); empty means the system temporary directory.
	Tmp string
}

// Control is hello-control's configuration.
type Control struct {
	Common
	// DoorCameraAllow are the private networks the door camera proxy may
	// reach (HELLO_DOOR_CAMERA_ALLOW, CIDRs); public addresses need no entry
	// and loopback and link-local ones are never reachable.
	DoorCameraAllow []netip.Prefix
	// Fax is the fax feature (HELLO_FAX_*); disabled unless HELLO_FAX_ENABLED.
	Fax Fax
	// RecordingVideoQuotaGB is hello-sip's HELLO_RECORDING_VIDEO_QUOTA_GB, read
	// so the alert at 80 percent and the gauge know the same limit (0 for none).
	RecordingVideoQuotaGB int
	DatabaseURL           string
	// Database is DatabaseURL parsed, so a malformed DSN fails at startup.
	Database *pgx.ConnConfig
	// MigrateOnStart (HELLO_MIGRATE_ON_START, default false) makes serve wait
	// for the database and apply pending migrations before it listens, for
	// installs with no separate migration step (a single host; the chart
	// migrates in an init container).
	MigrateOnStart bool
	// ValkeyAddr is read for the live registrations/calls API.
	ValkeyAddr string
	// ValkeySentinels and ValkeyMaster select a Sentinel-managed primary
	// instead of ValkeyAddr (HELLO_VALKEY_SENTINELS, HELLO_VALKEY_MASTER).
	ValkeySentinels []string
	ValkeyMaster    string
	// SIPDomain is the digest realm device HA1 values are computed for; it
	// must equal hello-sip's HELLO_SIP_DOMAIN.
	SIPDomain string
	// AuthFailLimit is hello-sip's HELLO_SIP_AUTH_FAIL_LIMIT, read so the
	// Diagnostics view can tell which throttled sources are blocked; set it
	// to the same value on both.
	AuthFailLimit int
	// BootstrapAdminPassword creates the first admin user when none exist.
	BootstrapAdminPassword string
	SessionTTL             time.Duration
	// EventRetentionDays is how long call events stay in the database
	// (HELLO_EVENT_RETENTION_DAYS, 1 to 30, default 7).
	EventRetentionDays int
	// IntegrationsAllowedCIDRs are the private ranges an outbound webhook
	// marked allowPrivate may reach (HELLO_INTEGRATIONS_ALLOWED_CIDRS; the
	// RFC 1918 ranges by default, "none" for no private target at all).
	// Loopback, link-local and metadata addresses are never allowed.
	IntegrationsAllowedCIDRs []netip.Prefix
	// DirectoryAllowPlaintextLDAP lets an LDAP directory connector use ldap://
	// without StartTLS (HELLO_DIRECTORY_ALLOW_PLAINTEXT_LDAP, lab only, off by
	// default; every use logs a warning). Certificate verification stays on.
	DirectoryAllowPlaintextLDAP bool
	// CRMUploadMaxMB (HELLO_CRM_UPLOAD_MAX_MB, default 50) is the largest
	// recording uploaded to a CRM that stores the file itself (Pipedrive);
	// a larger one is not sent.
	CRMUploadMaxMB int
	// MinIO (voicemail audio) and SMTP (voicemail email). SMTP is optional:
	// an empty SmtpHost disables the mailer.
	MinioEndpoint      string
	MinioAccessKey     string
	MinioSecretKey     string
	MinioSecure        bool
	SmtpHost           string
	SmtpPort           int
	SmtpUser, SmtpPass string
	SmtpFrom           string
	// SecretKey (HELLO_SECRET_KEY) seals trunk passwords; identical on every
	// hello-control and hello-sip.
	SecretKey string
	// Clients is the browser softphone's device and ICE settings.
	Clients Clients
	// Backup is where the PostgreSQL client programs and the staging
	// directory of backups are (HELLO_BACKUP_*, spec pbx-gaps S-2).
	Backup Backup
	// Prov is the phone provisioning listener (HELLO_PROV_*).
	Prov Prov
	// LDAP is the phone directory listener (HELLO_LDAP_*, spec pbx-gaps S-24).
	LDAP LDAP
	// Dial is the numbering context of the address books (HELLO_DIAL_*,
	// spec P-8): how a stored or dialled number reduces to a lookup key.
	Dial phonebook.Dialing
	// VoicePromptLanguage (HELLO_VOICEMAIL_LANGUAGE, default en) is the
	// language of the spoken voicemail prompts; Timezone words message times.
	VoicePromptLanguage string
	// AI is external AI access: OAuth and MCP (spec ai-external-access).
	AI AI
	// AIAgent is the in-product AI agent (HELLO_AI_*, spec ai-agent).
	AIAgent AIAgent
	// Syslog is the phone syslog sink (HELLO_SYSLOG_*).
	Syslog Syslog
	// Chat is the LAN chat widget listener (HELLO_MSG_CHAT_*).
	Chat Chat
	// MsgMediaMax (HELLO_MSG_MEDIA_MAX, bytes, default 16 MiB, at most
	// 100 MiB) is the largest inbound attachment the inbox keeps (spec
	// messaging-channels M-18).
	MsgMediaMax int64
	// MsgAIAuto (HELLO_MSG_AI_AUTO, default true) is the deployment-wide kill
	// switch of the inbox AI's auto-replies (spec messaging-channels M-30a):
	// false stops every auto-reply whatever the numbers say; triage and
	// drafts go on.
	MsgAIAuto bool
}

// Chat configures the LAN chat widget (spec messaging-channels M-28). The
// listener serves only /chat/* and /healthz, and starts only when LANAddr is
// set.
type Chat struct {
	// LANAddr (HELLO_MSG_CHAT_LAN_ADDR, default off) is where the listener
	// binds, for example :8087.
	LANAddr string
	// Enabled (HELLO_MSG_CHAT_ENABLED, default true) is the global kill
	// switch: false answers every /chat request with 503.
	Enabled bool
	// TrustedProxies (HELLO_MSG_CHAT_TRUSTED_PROXIES) may set
	// X-Forwarded-For; without them every visitor behind the ingress shares
	// its address and its limits.
	TrustedProxies []netip.Prefix
	// MaxInFlight (HELLO_MSG_CHAT_MAX_INFLIGHT, default 500) is the requests
	// in flight per pod before the listener answers 503.
	MaxInFlight int
	// MaxStreams (HELLO_MSG_CHAT_MAX_STREAMS, default 2000) is the open
	// visitor event streams per pod.
	MaxStreams int
}

// Syslog configures the phone syslog sink (phone-feature-parity S-27). It is
// off until a listen address is set.
type Syslog struct {
	// UDPAddr (HELLO_SYSLOG_UDP_ADDR) and TLSAddr (HELLO_SYSLOG_TLS_ADDR) are
	// the listen addresses; empty turns that listener off. The Service maps
	// the well-known ports 514 and 6514 onto them.
	UDPAddr, TLSAddr string
	// TLSCert and TLSKey (HELLO_SYSLOG_TLS_CERT, HELLO_SYSLOG_TLS_KEY) are
	// required with TLSAddr.
	TLSCert, TLSKey string
	// Host (HELLO_SYSLOG_HOST) is the address phones are told to send
	// syslog to; empty keeps syslog out of every phone configuration.
	Host string
	// Rate (HELLO_SYSLOG_RATE, default 20) is the sustained lines per second
	// kept per phone and Burst (HELLO_SYSLOG_BURST, default 200) the burst;
	// lines over it are dropped.
	Rate, Burst int
}

// Enabled reports whether the sink listens at all.
func (s Syslog) Enabled() bool { return s.UDPAddr != "" || s.TLSAddr != "" }

// syslog reads the HELLO_SYSLOG_* settings.
func (r *reader) syslog() Syslog {
	s := Syslog{
		UDPAddr: r.getenv("HELLO_SYSLOG_UDP_ADDR"),
		TLSAddr: r.getenv("HELLO_SYSLOG_TLS_ADDR"),
		TLSCert: r.getenv("HELLO_SYSLOG_TLS_CERT"),
		TLSKey:  r.getenv("HELLO_SYSLOG_TLS_KEY"),
		Host:    r.getenv("HELLO_SYSLOG_HOST"),
		Rate:    r.positiveInt("HELLO_SYSLOG_RATE", 20),
		Burst:   r.positiveInt("HELLO_SYSLOG_BURST", 200),
	}
	r.hostPort("HELLO_SYSLOG_UDP_ADDR", s.UDPAddr)
	r.hostPort("HELLO_SYSLOG_TLS_ADDR", s.TLSAddr)
	if s.Host != "" && !ntpRe.MatchString(s.Host) {
		r.fail("HELLO_SYSLOG_HOST", errors.New("must be a host name or address"))
	}
	switch {
	case (s.TLSCert == "") != (s.TLSKey == ""):
		r.fail("HELLO_SYSLOG_TLS_CERT", errors.New("HELLO_SYSLOG_TLS_CERT and HELLO_SYSLOG_TLS_KEY are set together"))
	case s.TLSAddr != "" && s.TLSCert == "":
		r.fail("HELLO_SYSLOG_TLS_CERT", errors.New("required with HELLO_SYSLOG_TLS_ADDR"))
	case s.TLSCert != "":
		if _, err := tls.LoadX509KeyPair(s.TLSCert, s.TLSKey); err != nil {
			r.fail("HELLO_SYSLOG_TLS_CERT", errors.New("cannot load the certificate and key"))
		}
	}
	return s
}

// AIAgent configures the in-product AI agent: an LLM endpoint reached
// through go-ai-sdk, the bounds of every model call and the background
// agents. The agent is off unless both BaseURL and Model are set.
type AIAgent struct {
	// Provider is HELLO_AI_PROVIDER: "openai" (any OpenAI-compatible
	// server, the default) or "anthropic".
	Provider string
	// BaseURL (HELLO_AI_BASE_URL), Model (HELLO_AI_MODEL) and APIKey
	// (HELLO_AI_API_KEY, may be empty). The key is never logged.
	BaseURL, Model, APIKey string
	// AllowPublic (HELLO_AI_ALLOW_PUBLIC_ENDPOINT) lets the endpoint resolve
	// to a public address.
	AllowPublic bool
	// StructuredOutput (HELLO_AI_STRUCTURED_OUTPUT) is "json_schema" or
	// "prompt".
	StructuredOutput string
	// Thinking (HELLO_AI_THINKING) is false for "off", the default: Hello
	// asks an OpenAI-compatible server not to let the model reason before
	// it answers. True for "on".
	Thinking bool
	// ValidationAttempts (HELLO_AI_VALIDATION_ATTEMPTS), MaxSteps
	// (HELLO_AI_MAX_STEPS), MaxConcurrency (HELLO_AI_MAX_CONCURRENCY) and
	// RequestsPerMinute (HELLO_AI_REQUESTS_PER_MINUTE).
	ValidationAttempts, MaxSteps, MaxConcurrency, RequestsPerMinute int
	// Timeout (HELLO_AI_TIMEOUT) bounds one model call.
	Timeout time.Duration
	// DailyTokenBudget (HELLO_AI_DAILY_TOKEN_BUDGET) is per UTC day across
	// replicas; background work stops at BackgroundBudgetPercent
	// (HELLO_AI_BACKGROUND_BUDGET_PERCENT, 1 to 100) of it.
	DailyTokenBudget        int64
	BackgroundBudgetPercent int
	// AgentStartDelay (HELLO_AI_AGENT_START_DELAY), AIOpsInterval
	// (HELLO_AI_AIOPS_INTERVAL, 0 disables the agent) and ExplainMinInterval
	// (HELLO_AI_EXPLAIN_MIN_INTERVAL).
	AgentStartDelay, AIOpsInterval, ExplainMinInterval time.Duration
}

// The reasons AIAgent.Enabled gives for being off.
const (
	AIReasonNotConfigured   = "not_configured"
	AIReasonIncompleteSetup = "incomplete_configuration"
)

// Enabled reports whether the agent runs: both BaseURL and Model are set.
// Otherwise reason is AIReasonNotConfigured (neither is set) or
// AIReasonIncompleteSetup (one is).
func (a AIAgent) Enabled() (enabled bool, reason string) {
	switch {
	case a.BaseURL != "" && a.Model != "":
		return true, ""
	case a.BaseURL == "" && a.Model == "":
		return false, AIReasonNotConfigured
	}
	return false, AIReasonIncompleteSetup
}

// LogValue keeps the API key out of logs.
func (a AIAgent) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("provider", a.Provider),
		slog.String("base_url", telemetry.RedactURL(a.BaseURL)),
		slog.String("model", a.Model),
		slog.Bool("allow_public", a.AllowPublic),
	)
}

// AI is the OAuth authorization server and MCP server configuration. An
// empty PublicURL disables both.
type AI struct {
	// PublicURL is HELLO_PUBLIC_URL, scheme and host only, no trailing
	// slash: the issuer and the base of the resource identifiers.
	PublicURL string
	// AccessTTL (HELLO_OAUTH_ACCESS_TTL), RefreshIdle
	// (HELLO_OAUTH_REFRESH_TTL) and RefreshMax (HELLO_OAUTH_REFRESH_MAX).
	AccessTTL, RefreshIdle, RefreshMax time.Duration
	// DCR (HELLO_OAUTH_DCR) enables dynamic client registration;
	// CIMDAllowPrivate (HELLO_OAUTH_CIMD_ALLOW_PRIVATE) lets client ID
	// metadata documents come from private addresses.
	DCR, CIMDAllowPrivate bool
	// MCPAllowedOrigins (HELLO_MCP_ALLOWED_ORIGINS) are browser origins
	// trusted on /mcp besides PublicURL's.
	MCPAllowedOrigins []string
}

// Enabled reports whether OAuth and MCP are served.
func (a AI) Enabled() bool { return a.PublicURL != "" }

// Prov is hello-control's phone provisioning configuration (spec
// phone-auto-provisioning-service, Interfaces). The listener is enabled
// when HELLO_PROV_PUBLIC_URL is set; every other key is still checked for
// syntax when it is not.
type Prov struct {
	// Addr (HELLO_PROV_ADDR, default :8083) is the provisioning listener.
	Addr string
	// PublicURL (HELLO_PROV_PUBLIC_URL) is the https:// base phones reach
	// the listener at, without a path; the plain-HTTP boot and CA URLs use
	// the same host.
	PublicURL *url.URL
	// SIPServer (HELLO_PROV_SIP_SERVER, default HELLO_SIP_ADVERTISED_ADDR)
	// is the host:port rendered configs register with.
	SIPServer string
	// SIPTLSServer (HELLO_PROV_SIP_TLS_SERVER, host:port) is the SIP-over-TLS
	// address rendered configs register with for the models SIPTLSModels
	// selects; empty keeps every phone on UDP (phone-feature-parity S-14).
	SIPTLSServer string
	// SIPTLSModels (HELLO_PROV_SIP_TLS_MODELS, comma separated, default
	// "grandstream:WP") are the vendors ("grandstream") or vendor model
	// prefixes ("grandstream:WP8") provisioned for TLS once SIPTLSServer is
	// set. Taking a model out switches it back to UDP at its next resync.
	SIPTLSModels []string
	// SIPBackupServers (HELLO_PROV_SIP_BACKUP_SERVERS, comma separated
	// host:port, at most 2) are the backup registrars rendered configs name
	// for the phones that can take one: Yealink and Poly (second server),
	// Grandstream (secondary SIP server and backup outbound proxy), Fanvil
	// (backup server) and Snom (both, in the outbound proxy list). Set, it
	// overrides the HA node list; empty, the backups come from the HA node
	// list: the other READY hello-sip nodes when phones register with a node
	// directly, none behind an edge such as Kamailio (phone-feature-parity
	// S-20).
	SIPBackupServers []string
	// SIPSRV (HELLO_PROV_SIP_SRV, a DNS name) switches Grandstream phones,
	// and Yealink and Poly phones on UDP, to DNS SRV mode: they register
	// with this name and resolve the SIP servers from its SRV records
	// (Yealink and Poly through DNS-NAPTR, which falls back to SRV). Empty
	// keeps A-record mode, the default until the failover lab test passes.
	SIPSRV string
	// SIPTCPModels (HELLO_PROV_SIP_TCP_MODELS, same format, default none)
	// are provisioned to register over TCP with SIPServer (S-13).
	SIPTCPModels []string
	// DSCPSIP and DSCPRTP (HELLO_DSCP_SIP, HELLO_DSCP_RTP; defaults 26 and
	// 46) are the QoS values rendered configs carry, the same ones hello-sip
	// marks its sockets with (spec phone-feature-parity S-21).
	DSCPSIP int
	DSCPRTP int
	// RTCPXR (HELLO_PROV_RTCPXR, default off) provisions the phones that
	// support it (Grandstream WP8xx) to publish RTCP-XR voice-quality reports
	// to the SIP server (phone-feature-parity S-36).
	RTCPXR bool
	// RegisterExpiry is the registration expiry rendered configs carry:
	// HELLO_SIP_REGISTER_MAX_EXPIRES (default 1h), the same value hello-sip
	// caps registrations at, so it is always inside its window.
	RegisterExpiry time.Duration
	// TrustedProxies (HELLO_PROV_TRUSTED_PROXIES) may set X-Forwarded-Proto
	// and X-Forwarded-For.
	TrustedProxies []netip.Prefix
	// TokenGrace (HELLO_PROV_TOKEN_GRACE, default 7d) keeps a rotated
	// token valid until the phone first fetches with the new one.
	TokenGrace time.Duration
	// Resync (HELLO_PROV_RESYNC, default 24h, at least 1m) is the phones'
	// re-check interval.
	Resync time.Duration
	// BookRefresh (HELLO_PROV_BOOK_REFRESH, default 15m, at least 1m) is how
	// often phones that have a refresh setting re-fetch their address book.
	BookRefresh time.Duration
	// Timezone (HELLO_PROV_TIMEZONE, default UTC) and NTP
	// (HELLO_PROV_NTP, default pool.ntp.org) set the phones' clocks.
	Timezone string
	NTP      string
	// AuditRetention (HELLO_PROV_AUDIT_RETENTION, default 90d) is how long
	// fetch audit rows are kept.
	AuditRetention time.Duration
	// Rate limits (HELLO_PROV_RATE_IP_PER_MIN 60,
	// HELLO_PROV_RATE_DENIED_PER_10MIN 10, HELLO_PROV_RATE_PHONE_PER_HOUR
	// 30).
	RateIPPerMin       int
	RateDeniedPer10Min int
	RatePhonePerHour   int
	// CACert (HELLO_PROV_CA_CERT) is the PEM file served at /p/ca.crt.
	CACert string
	// TLSCert and TLSKey (HELLO_PROV_TLS_CERT, HELLO_PROV_TLS_KEY) put TLS
	// on the listener itself (the compose lab); both or neither.
	TLSCert, TLSKey string
	// BootCIDRs (HELLO_PROV_BOOT_CIDRS) limits the trust-on-first-use
	// hand-off to these sources; empty allows any.
	BootCIDRs []netip.Prefix
	// AutoResync (HELLO_PROV_AUTO_RESYNC, default false) makes
	// hello-control push a check-sync to a phone, debounced 30s, after a
	// change to what its configuration renders from.
	AutoResync bool
	// SCEP (HELLO_SCEP, default true) serves the SCEP endpoint
	// /p/<token>/scep and the device CA and CRL; false turns them off
	// everywhere (404) and stops rendering SCEP settings. SCEP is still off
	// per phone group until an administrator switches it on there
	// (phone-feature-parity S-25).
	SCEP bool
	// Redirect holds vendor redirect credentials set by the deployment.
	Redirect ProvRedirect
}

// LDAP is the read-only phone directory (spec pbx-gaps S-24): LDAPS on Addr,
// optionally StartTLS on StartTLSAddr. Plain LDAP is never served.
type LDAP struct {
	// Enabled (HELLO_LDAP_ENABLED, default false) turns the listener on.
	Enabled bool
	// Addr (HELLO_LDAP_ADDR, default :636) is the LDAPS listener.
	Addr string
	// StartTLSAddr (HELLO_LDAP_STARTTLS_ADDR, default unset) is an optional
	// listener that offers StartTLS and refuses everything else until it.
	StartTLSAddr string
	// Base (HELLO_LDAP_BASE, default dc=hello,dc=local) is the base DN.
	Base string
	// Anon (HELLO_LDAP_ANON, default false) allows an anonymous bind, which
	// sees the extensions and company books only.
	Anon bool
	// TLSCert and TLSKey (HELLO_LDAP_TLS_CERT, HELLO_LDAP_TLS_KEY) are the
	// server certificate pair, required when LDAP is enabled.
	TLSCert, TLSKey string
	// PublicPort (HELLO_LDAP_PUBLIC_PORT, default 636) is the port phones are
	// given: the Service's, which can differ from the listener's.
	PublicPort int
}

// Enabled reports whether hello-control serves provisioning.
func (p Prov) Enabled() bool { return p.PublicURL != nil }

// ProvRedirect holds the vendor redirect-service credentials from the
// deployment (spec S-11); each vendor's group is all set or all empty, and
// a set group takes precedence over credentials stored through the UI.
type ProvRedirect struct {
	SnomKeyID, SnomKeySecret       string // HELLO_PROV_SNOM_KEY_ID, _KEY_SECRET
	YealinkKey, YealinkSecret      string // HELLO_PROV_YEALINK_KEY, _SECRET
	YMCSClientID, YMCSClientSecret string // HELLO_PROV_YMCS_CLIENT_ID, _CLIENT_SECRET
	YMCSRegion                     string // HELLO_PROV_YMCS_REGION
	GDMSClientID, GDMSClientSecret string // HELLO_PROV_GDMS_CLIENT_ID, _CLIENT_SECRET
	GDMSUsername, GDMSPassword     string // HELLO_PROV_GDMS_USERNAME, _PASSWORD
	GDMSRegion, GDMSSiteID         string // HELLO_PROV_GDMS_REGION, _SITE_ID
}

// SIP is hello-sip's configuration. The bind address is where the node
// listens; the advertised address is what it puts in Via/Contact (spec §18).
type SIP struct {
	Common
	// Fax is the fax feature (HELLO_FAX_*); disabled unless HELLO_FAX_ENABLED.
	Fax             Fax
	ValkeyAddr      string
	ValkeySentinels []string
	ValkeyMaster    string
	SIPBindAddr     string
	// SIPTLSAddr (HELLO_SIP_TLS_ADDR) is where hello-sip also takes SIP over
	// mutual TLS from the edge (Kamailio), for the traffic of browsers
	// (clients-webrtc-mobile-video S-12); empty turns it off. SIPTLSCert and
	// SIPTLSKey are its certificate, SIPTLSCA the CA that signs the edge's
	// certificate too; the edge must present one.
	SIPTLSAddr, SIPTLSCert, SIPTLSKey, SIPTLSCA string
	SIPAdvertisedAddr                           string
	// DatabaseURL is used read-only for the configuration snapshot and to
	// insert CDRs.
	DatabaseURL string
	Database    *pgx.ConnConfig
	// SIPDomain is the digest realm and the host part of every AOR.
	SIPDomain          string
	NonceSecret        string
	RegisterMinExpires time.Duration
	RegisterMaxExpires time.Duration
	RingTimeout        time.Duration
	AuthFailLimit      int
	AuthFailWindow     time.Duration
	StateTimeout       time.Duration
	// PushRate (HELLO_PROV_PUSH_RATE, default 20) is how many check-sync
	// pushes the cluster sends per minute.
	PushRate int
	// IntegrationsAllowedCIDRs are the private ranges the CRM caller-name
	// lookup may reach (a self-hosted Odoo or Bitrix24); the same setting
	// as hello-control's.
	IntegrationsAllowedCIDRs []netip.Prefix
	// VoicePromptLanguage (HELLO_VOICEMAIL_LANGUAGE, default en) is the
	// language of the spoken voicemail prompts. Timezone (HELLO_TIMEZONE,
	// else HELLO_PROV_TIMEZONE, else UTC) is the zone message times are
	// spoken in. Dial (HELLO_DIAL_*) reduces a caller's number to the lookup
	// key of the address books, so a message can name a known contact.
	VoicePromptLanguage string
	Timezone            string
	Dial                phonebook.Dialing
	// ClientAuthKey and ClientAuthKeyPrevious (HELLO_CLIENT_AUTH_KEY and
	// HELLO_CLIENT_AUTH_KEY_PREVIOUS) derive the digest secret of a web
	// device; empty turns derived credentials off. A credential made under
	// either key is accepted, so rotating the key drops no registered client.
	ClientAuthKey         string
	ClientAuthKeyPrevious string
	// MaxContacts (HELLO_SIP_MAX_CONTACTS, default 10) caps the bindings of
	// one AOR.
	MaxContacts int
	// SecretKey (HELLO_SECRET_KEY) opens trunk passwords sealed by
	// hello-control and the text-to-speech key.
	SecretKey      string
	MinioEndpoint  string
	MinioAccessKey string
	MinioSecretKey string
	MinioSecure    bool
	// TrustedProxies (HELLO_SIP_TRUSTED_PROXIES) are the SIP balancers whose
	// Path headers are stored and whose X-Hello-Client is believed.
	TrustedProxies []netip.Prefix
	// DrainTimeout bounds how long a draining node waits for its calls.
	DrainTimeout time.Duration
	// RolloutWait bounds how long a node told to stop waits for the restart
	// token and a READY peer before it drains (lifecycle.RolloutGate); 0
	// turns the gate off (the default; kw sets it).
	RolloutWait time.Duration
	// MemberHeartbeat is how often the node refreshes its membership record.
	MemberHeartbeat time.Duration
	// MaxCallDuration ends a connected call that has run this long (both
	// legs get BYE), so a call whose phones vanished without BYE is cleared.
	MaxCallDuration time.Duration
	// SessionExpires (HELLO_SIP_SESSION_EXPIRES_SECONDS, default 1800; 0
	// turns session timers off) is the RFC 4028 Session-Expires Hello
	// requests and applies on legs to phones; SessionMinSE
	// (HELLO_SIP_SESSION_MIN_SE_SECONDS, default 90) is the smallest
	// interval it accepts from a peer (422 below it).
	SessionExpires time.Duration
	SessionMinSE   time.Duration
	// SessionTimersTrunks (HELLO_SIP_SESSION_TIMERS_TRUNKS, default false) is
	// what a trunk whose session-timers setting is "default" does: false
	// leaves its calls without a session timer unless the carrier asks for
	// one, true requests and keeps one. A trunk set to "on" or "off" ignores
	// it; SessionExpires 0 turns session timers off for every trunk.
	SessionTimersTrunks bool
	// MediaDeadAfter (HELLO_MEDIA_DEAD_SECONDS, default 60; 0 turns it off)
	// ends an anchored call that carried no RTP in either direction for this
	// long, unless it is on hold.
	MediaDeadAfter time.Duration
	// Server paging (phonebooks-ptt spec P-12): a page ends after
	// PageMaxDuration (HELLO_PAGE_MAX_SECONDS, 120 s); a node runs at most
	// PageConcurrent pages (HELLO_PAGE_CONCURRENT, 5) of at most PageFanout
	// legs (HELLO_PAGE_FANOUT, 200).
	PageMaxDuration time.Duration
	PageConcurrent  int
	PageFanout      int
	// DoorHangup is how long a call with a door station stays up after the
	// door-open code was sent, when the station is set to hang up after
	// open (HELLO_DOOR_HANGUP_SECONDS, 3 s; spec phone-feature-parity S-47).
	DoorHangup time.Duration
	// A paging group with a multicast channel also sends the page there:
	// PageMulticastIface (HELLO_PAGE_MULTICAST_IFACE, default the system's
	// choice) is the network interface the packets leave on, which must be on
	// the phones' LAN, and PageMulticastTTL (HELLO_PAGE_MULTICAST_TTL, 1)
	// how many routers they may cross.
	PageMulticastIface string
	PageMulticastTTL   int
	// RTPPortMin and RTPPortMax (HELLO_RTP_PORT_MIN/MAX, default
	// 20000-21000) are the UDP port range anchored media sessions draw
	// their relay sockets from.
	RTPPortMin int
	RTPPortMax int
	// DSCPSIP (HELLO_DSCP_SIP, default 26, CS3) marks the SIP socket and
	// DSCPRTP (HELLO_DSCP_RTP, default 46, EF) the relay RTP sockets; 0 to
	// 63 (spec phone-feature-parity S-21).
	DSCPSIP int
	DSCPRTP int
	// MediaForceAnchor (HELLO_MEDIA_FORCE_ANCHOR, default false) anchors
	// every call's media regardless of the per-call triggers (spec S-1d).
	MediaForceAnchor bool
	// MediaRecordingNotice (HELLO_MEDIA_RECORDING_NOTICE, default true)
	// plays the recording-notice announcement before a recording starts.
	MediaRecordingNotice bool
	// MediaAnchorHost (HELLO_MEDIA_ANCHOR_HOST, default empty) is the
	// IPv4 the anchored-media SDP answers advertise: the address LAN
	// phones send their RTP to (the node IP under hostNetwork). Empty
	// keeps the old behaviour of mirroring the offer's own c= address,
	// which only carries audio when the peer can reach the pod directly.
	MediaAnchorHost string
	// MediaWebRTCEnabled (HELLO_MEDIA_WEBRTC_ENABLED, default false) lets
	// the anchor accept webrtc-profile legs (clients S-3, S-4): ICE-lite
	// and DTLS-SRTP from browsers and apps on one shared UDP port.
	MediaWebRTCEnabled bool
	// MediaWebRTCPort (HELLO_MEDIA_WEBRTC_PORT, default 21100) is that
	// port; it lies outside the RTP range.
	MediaWebRTCPort int
	// MediaWebRTCPublicIP (HELLO_MEDIA_WEBRTC_PUBLIC_IP, default empty) is
	// an extra candidate address for clients outside the LAN.
	MediaWebRTCPublicIP string
	// MediaWebRTCAllowCleartextHop (HELLO_MEDIA_WEBRTC_ALLOW_CLEARTEXT_HOP,
	// default false) permits WebRTC calls while the Kamailio to hello-sip
	// hop is not TLS: the fingerprint then travels in the clear on that hop.
	MediaWebRTCAllowCleartextHop bool
	// VideoEnabled (HELLO_VIDEO_ENABLED, default true) lets calls between web
	// clients carry video (clients S-36); off, every video section is answered
	// with port 0. VideoMaxKbps (HELLO_VIDEO_MAX_KBPS, default 1500) is the
	// per-direction ceiling of a call's video, written as b=AS and enforced as
	// a rate cap on the relay; VideoMaxSessions (HELLO_VIDEO_MAX_SESSIONS,
	// default 20) the number of calls one node carries video for.
	VideoEnabled     bool
	VideoMaxKbps     int
	VideoMaxSessions int
	// RecordingVideo (HELLO_RECORDING_VIDEO, default true) keeps the video of
	// a recorded call (S-42); RecordingVideoSegment (HELLO_RECORDING_VIDEO_SEGMENT,
	// default 10s) and RecordingVideoSegmentBytes (HELLO_RECORDING_VIDEO_SEGMENT_BYTES,
	// default 4 MiB) cut its fragments; RecordingVideoQuotaGB
	// (HELLO_RECORDING_VIDEO_QUOTA_GB, default 200, 0 for none) stops new video
	// recordings when the video stored reaches it.
	RecordingVideo             bool
	RecordingVideoSegment      time.Duration
	RecordingVideoSegmentBytes int
	RecordingVideoQuotaGB      int
	// MediaDTLS (HELLO_MEDIA_DTLS, default true) lets the anchor terminate
	// DTLS-SRTP (phone-feature-parity S-16); off, an offer that carries only
	// DTLS is refused with 488 and no device is offered it. MediaICE
	// (HELLO_MEDIA_ICE, default true) lets the anchor answer ICE offers as
	// ICE-lite; off, ICE attributes are ignored.
	MediaDTLS bool
	MediaICE  bool
	// HATakeoverEnabled (HELLO_HA_TAKEOVER_ENABLED, default true) lets the
	// node poll for orphaned dialogs and take calls over; disabling it
	// leaves the node replication-only.
	HATakeoverEnabled bool
	// HATakeoverPoll (HELLO_HA_TAKEOVER_POLL, default 1s) is the base
	// interval between orphan scans.
	HATakeoverPoll time.Duration
	// HATakeoverJitter (HELLO_HA_TAKEOVER_JITTER, default 500ms) is the
	// random extra delay (0..jitter) added to each poll, so two survivors
	// do not scan in lockstep (thundering herd).
	HATakeoverJitter time.Duration
}

// LogValue keeps the database password out of logs.
func (c Control) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("node_id", c.NodeID),
		slog.String("http_addr", c.HTTPAddr),
		slog.String("database_url", telemetry.RedactURL(c.DatabaseURL)),
		slog.String("valkey_addr", c.ValkeyAddr),
		slog.String("sip_domain", c.SIPDomain),
		slog.Bool("prov_enabled", c.Prov.Enabled()),
	)
}

// LogValue keeps the database password and nonce secret out of logs.
func (c SIP) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("node_id", c.NodeID),
		slog.String("http_addr", c.HTTPAddr),
		slog.String("sip_bind", c.SIPBindAddr),
		slog.String("sip_tls", c.SIPTLSAddr),
		slog.String("sip_advertised", c.SIPAdvertisedAddr),
		slog.String("sip_domain", c.SIPDomain),
		slog.String("valkey_addr", c.ValkeyAddr),
		slog.String("database_url", telemetry.RedactURL(c.DatabaseURL)),
	)
}

// LoadControl reads hello-control's configuration through getenv.
func LoadControl(getenv func(string) string) (Control, error) {
	r := reader{getenv: getenv}
	c := Control{
		Common:                 r.common(":8081"),
		DatabaseURL:            r.required("HELLO_DATABASE_URL"),
		ValkeyAddr:             r.optional("HELLO_VALKEY_ADDR", ""),
		SIPDomain:              r.required("HELLO_SIP_DOMAIN"),
		AuthFailLimit:          r.positiveInt("HELLO_SIP_AUTH_FAIL_LIMIT", 10),
		BootstrapAdminPassword: r.optional("HELLO_BOOTSTRAP_ADMIN_PASSWORD", ""),
		SessionTTL:             r.duration("HELLO_SESSION_TTL", 12*time.Hour),
	}
	c.MigrateOnStart = r.boolean("HELLO_MIGRATE_ON_START")
	c.Fax = r.fax()
	c.RecordingVideoQuotaGB = r.quotaGB()
	c.EventRetentionDays = r.positiveInt("HELLO_EVENT_RETENTION_DAYS", 7)
	if c.EventRetentionDays > 30 {
		r.fail("HELLO_EVENT_RETENTION_DAYS", errors.New("must be between 1 and 30"))
	}
	c.IntegrationsAllowedCIDRs = r.allowedCIDRs("HELLO_INTEGRATIONS_ALLOWED_CIDRS")
	c.DirectoryAllowPlaintextLDAP = r.boolean("HELLO_DIRECTORY_ALLOW_PLAINTEXT_LDAP")
	c.CRMUploadMaxMB = r.positiveInt("HELLO_CRM_UPLOAD_MAX_MB", 50)
	c.Database = r.database(c.DatabaseURL)
	c.DoorCameraAllow = r.cameraAllow()
	c.ValkeyAddr, c.ValkeySentinels, c.ValkeyMaster = r.valkey()
	c.SecretKey = r.secretKey()
	r.minio(&c.MinioEndpoint, &c.MinioAccessKey, &c.MinioSecretKey, &c.MinioSecure)
	c.SmtpHost = r.getenv("SMTP_HOST")
	if c.SmtpHost != "" {
		c.SmtpPort = r.smtpPort()
		c.SmtpUser = r.getenv("SMTP_USER")
		c.SmtpPass = r.getenv("SMTP_PASS")
		c.SmtpFrom = r.required("SMTP_FROM")
	}
	if c.SessionTTL == 0 {
		r.fail("HELLO_SESSION_TTL", errors.New("must be positive")) // a zero TTL makes every login expire at once
	}
	c.Backup = Backup{Tmp: r.getenv("HELLO_BACKUP_TMP")}
	c.Prov = r.prov()
	c.LDAP = r.ldap()
	c.Dial = r.dialing()
	c.VoicePromptLanguage = r.optional("HELLO_VOICEMAIL_LANGUAGE", "en")
	c.AI = r.ai()
	c.AIAgent = r.aiAgent()
	c.Clients = r.clients()
	c.Syslog = r.syslog()
	c.Chat = r.chat()
	c.MsgMediaMax = int64(r.positiveInt("HELLO_MSG_MEDIA_MAX", 16<<20))
	if c.MsgMediaMax > 100<<20 {
		r.fail("HELLO_MSG_MEDIA_MAX", errors.New("must be at most 104857600 (100 MiB)"))
	}
	c.MsgAIAuto = true
	switch r.getenv("HELLO_MSG_AI_AUTO") {
	case "", "true":
	case "false":
		c.MsgAIAuto = false
	default:
		r.fail("HELLO_MSG_AI_AUTO", errors.New("must be true or false"))
	}
	return c, r.err()
}

// chat reads the HELLO_MSG_CHAT_* settings.
func (r *reader) chat() Chat {
	c := Chat{
		LANAddr:        r.getenv("HELLO_MSG_CHAT_LAN_ADDR"),
		Enabled:        true,
		TrustedProxies: r.prefixes("HELLO_MSG_CHAT_TRUSTED_PROXIES"),
		MaxInFlight:    r.positiveInt("HELLO_MSG_CHAT_MAX_INFLIGHT", 500),
		MaxStreams:     r.positiveInt("HELLO_MSG_CHAT_MAX_STREAMS", 2000),
	}
	switch r.getenv("HELLO_MSG_CHAT_ENABLED") {
	case "", "true":
	case "false":
		c.Enabled = false
	default:
		r.fail("HELLO_MSG_CHAT_ENABLED", errors.New("must be true or false"))
	}
	r.hostPort("HELLO_MSG_CHAT_LAN_ADDR", c.LANAddr)
	return c
}

// cameraAllow reads HELLO_DOOR_CAMERA_ALLOW. The error names the key and
// never echoes the value.
func (r *reader) cameraAllow() []netip.Prefix {
	v := r.getenv("HELLO_DOOR_CAMERA_ALLOW")
	if strings.TrimSpace(v) == "" {
		return nil
	}
	p, err := safehttp.ParseAllow(v)
	if err != nil {
		r.fail("HELLO_DOOR_CAMERA_ALLOW", errors.New("must list private CIDR prefixes such as 192.168.10.0/24 (not loopback or link-local)"))
		return nil
	}
	return p
}

// Clients is the browser softphone's settings on hello-control.
type Clients struct {
	// AuthKey and AuthKeyPrevious (HELLO_CLIENT_AUTH_KEY, _PREVIOUS) derive
	// the digest secret of a web device; hello-sip holds the same keys. Empty
	// AuthKey turns web devices off (the enrolment routes answer 503).
	AuthKey         string
	AuthKeyPrevious string
	// MaxDevices (HELLO_CLIENT_MAX_DEVICES, default 5) caps the web devices
	// of one user.
	MaxDevices int
	// WSSURL (HELLO_WSS_URL) is the WebSocket address the softphone
	// registers at, returned with the credentials.
	WSSURL string
	// STUNURLs and TURNURLs (HELLO_STUN_URLS, HELLO_TURN_URLS, comma
	// separated) are handed to the softphone; STUN defaults to the plain
	// turn: hosts. TURNSecret (HELLO_TURN_SECRET) is coturn's
	// static-auth-secret and TURNTTL (HELLO_TURN_TTL, default 1h) the
	// lifetime of a credential made from it.
	STUNURLs   []string
	TURNURLs   []string
	TURNSecret string
	TURNTTL    time.Duration
}

// clientKey reads a client credential key: at least 32 bytes, never echoed.
func (r *reader) clientKey(key string) string {
	k := r.getenv(key)
	if k != "" && len(k) < 32 {
		r.fail(key, errors.New("must be at least 32 bytes; generate one with: openssl rand -base64 32"))
	}
	return k
}

// urlList reads a comma separated list of URIs that must start with one of
// the schemes.
func (r *reader) urlList(key string, schemes ...string) []string {
	var out []string
	for _, u := range strings.Split(r.getenv(key), ",") {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if !slices.ContainsFunc(schemes, func(p string) bool { return strings.HasPrefix(u, p) }) || strings.ContainsAny(u, " \t\n\"") {
			r.fail(key, fmt.Errorf("%q must start with %s", u, strings.Join(schemes, " or ")))
			continue
		}
		out = append(out, u)
	}
	return out
}

func (r *reader) clients() Clients {
	c := Clients{
		AuthKey:         r.clientKey("HELLO_CLIENT_AUTH_KEY"),
		AuthKeyPrevious: r.clientKey("HELLO_CLIENT_AUTH_KEY_PREVIOUS"),
		MaxDevices:      r.positiveInt("HELLO_CLIENT_MAX_DEVICES", 5),
		WSSURL:          r.optional("HELLO_WSS_URL", ""),
		STUNURLs:        r.urlList("HELLO_STUN_URLS", "stun:", "stuns:"),
		TURNURLs:        r.urlList("HELLO_TURN_URLS", "turn:", "turns:"),
		TURNSecret:      r.getenv("HELLO_TURN_SECRET"),
		TURNTTL:         r.duration("HELLO_TURN_TTL", time.Hour),
	}
	if c.AuthKeyPrevious != "" && c.AuthKey == "" {
		r.fail("HELLO_CLIENT_AUTH_KEY_PREVIOUS", errors.New("needs HELLO_CLIENT_AUTH_KEY"))
	}
	// A plain ws scheme is accepted on purpose, for a lab without TLS.
	if u, err := url.Parse(c.WSSURL); c.WSSURL != "" && (err != nil || (u.Scheme != "wss" && u.Scheme != "ws")) {
		r.fail("HELLO_WSS_URL", errors.New("must be a wss (or ws) URL"))
	}
	if len(c.TURNURLs) > 0 && len(c.TURNSecret) < 16 {
		r.fail("HELLO_TURN_SECRET", errors.New("is required with HELLO_TURN_URLS and must be at least 16 bytes"))
	}
	if c.TURNTTL < time.Minute || c.TURNTTL > 24*time.Hour {
		r.fail("HELLO_TURN_TTL", errors.New("must be between 1m and 24h"))
	}
	return c
}

// ai reads HELLO_PUBLIC_URL, HELLO_OAUTH_* and HELLO_MCP_ALLOWED_ORIGINS.
func (r *reader) ai() AI {
	a := AI{
		AccessTTL:         r.duration("HELLO_OAUTH_ACCESS_TTL", time.Hour),
		RefreshIdle:       r.days("HELLO_OAUTH_REFRESH_TTL", 30*24*time.Hour),
		RefreshMax:        r.days("HELLO_OAUTH_REFRESH_MAX", 90*24*time.Hour),
		DCR:               r.boolean("HELLO_OAUTH_DCR"),
		CIMDAllowPrivate:  r.boolean("HELLO_OAUTH_CIMD_ALLOW_PRIVATE"),
		MCPAllowedOrigins: r.origins("HELLO_MCP_ALLOWED_ORIGINS"),
	}
	if v := r.getenv("HELLO_PUBLIC_URL"); v != "" {
		if o, ok := origin(v); ok && (o.Scheme == "https" || o.Hostname() == "localhost") {
			a.PublicURL = o.String()
		} else {
			r.fail("HELLO_PUBLIC_URL", errors.New("must be https:// with a host and nothing else (http://localhost is accepted for tests)"))
		}
	}
	for key, d := range map[string]time.Duration{"HELLO_OAUTH_ACCESS_TTL": a.AccessTTL, "HELLO_OAUTH_REFRESH_TTL": a.RefreshIdle, "HELLO_OAUTH_REFRESH_MAX": a.RefreshMax} {
		if d <= 0 {
			r.fail(key, errors.New("must be positive"))
		}
	}
	if a.RefreshIdle > a.RefreshMax {
		r.fail("HELLO_OAUTH_REFRESH_TTL", errors.New("must not exceed HELLO_OAUTH_REFRESH_MAX"))
	}
	return a
}

// aiAgent reads the HELLO_AI_* settings.
func (r *reader) aiAgent() AIAgent {
	a := AIAgent{
		Provider:                r.optional("HELLO_AI_PROVIDER", "openai"),
		BaseURL:                 r.getenv("HELLO_AI_BASE_URL"),
		Model:                   r.getenv("HELLO_AI_MODEL"),
		APIKey:                  r.getenv("HELLO_AI_API_KEY"),
		AllowPublic:             r.boolean("HELLO_AI_ALLOW_PUBLIC_ENDPOINT"),
		StructuredOutput:        r.optional("HELLO_AI_STRUCTURED_OUTPUT", "json_schema"),
		ValidationAttempts:      r.positiveInt("HELLO_AI_VALIDATION_ATTEMPTS", 3),
		MaxSteps:                r.positiveInt("HELLO_AI_MAX_STEPS", 8),
		MaxConcurrency:          r.positiveInt("HELLO_AI_MAX_CONCURRENCY", 2),
		RequestsPerMinute:       r.positiveInt("HELLO_AI_REQUESTS_PER_MINUTE", 30),
		Timeout:                 r.duration("HELLO_AI_TIMEOUT", 180*time.Second),
		BackgroundBudgetPercent: r.positiveInt("HELLO_AI_BACKGROUND_BUDGET_PERCENT", 80),
		AgentStartDelay:         r.duration("HELLO_AI_AGENT_START_DELAY", 2*time.Minute),
		AIOpsInterval:           r.duration("HELLO_AI_AIOPS_INTERVAL", 60*time.Second),
		ExplainMinInterval:      r.duration("HELLO_AI_EXPLAIN_MIN_INTERVAL", 10*time.Minute),
		DailyTokenBudget:        2_000_000,
	}
	if v := r.getenv("HELLO_AI_DAILY_TOKEN_BUDGET"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			r.fail("HELLO_AI_DAILY_TOKEN_BUDGET", errors.New("must be a positive integer"))
		}
		a.DailyTokenBudget = n
	}
	if a.Provider != "openai" && a.Provider != "anthropic" {
		r.fail("HELLO_AI_PROVIDER", errors.New("must be openai or anthropic"))
	}
	if a.StructuredOutput != "json_schema" && a.StructuredOutput != "prompt" {
		r.fail("HELLO_AI_STRUCTURED_OUTPUT", errors.New("must be json_schema or prompt"))
	}
	switch thinking := r.optional("HELLO_AI_THINKING", "off"); thinking {
	case "off":
	case "on":
		a.Thinking = true
	default:
		r.fail("HELLO_AI_THINKING", errors.New("must be off or on"))
	}
	if a.BackgroundBudgetPercent > 100 {
		r.fail("HELLO_AI_BACKGROUND_BUDGET_PERCENT", errors.New("must be between 1 and 100"))
	}
	if a.Timeout == 0 {
		r.fail("HELLO_AI_TIMEOUT", errors.New("must be positive"))
	}
	if a.BaseURL != "" {
		if u, err := url.Parse(a.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			r.fail("HELLO_AI_BASE_URL", errors.New("must be an http:// or https:// URL with a host and no credentials"))
		}
	}
	return a
}

// origin parses v as a bare origin: http or https, a host, and no path,
// query, fragment or credentials. It returns it without a trailing slash.
func origin(v string) (*url.URL, bool) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, false
	}
	u.Path = ""
	return u, true
}

// origins reads a comma-separated list of origins.
func (r *reader) origins(key string) []string {
	v := r.getenv(key)
	if v == "" {
		return nil
	}
	var out []string
	for _, s := range strings.Split(v, ",") {
		o, ok := origin(strings.TrimSpace(s))
		if !ok {
			r.fail(key, errors.New("each entry must be an origin such as https://app.example.com"))
			continue
		}
		out = append(out, o.String())
	}
	return out
}

// boolean reads "true" or "false"; empty is false.
func (r *reader) boolean(key string) bool {
	switch r.getenv(key) {
	case "", "false":
		return false
	case "true":
		return true
	}
	r.fail(key, errors.New("must be true or false"))
	return false
}

// booleanDefault reads "true" or "false"; empty is def.
func (r *reader) booleanDefault(key string, def bool) bool {
	if r.getenv(key) == "" {
		return def
	}
	return r.boolean(key)
}

// ntpRe is the shape of an NTP server name or address.
var ntpRe = regexp.MustCompile(`^[A-Za-z0-9.:-]{1,253}$`)

// tzRe is the shape of a time zone name (IANA, e.g. Europe/Brussels). The
// phones interpret it, so it is not loaded here.
var tzRe = regexp.MustCompile(`^[A-Za-z0-9_+./-]{1,64}$`)

// digitsRe is a run of digits: a dialling prefix or a country code.
var digitsRe = regexp.MustCompile(`^[0-9]+$`)

// dialing reads HELLO_DIAL_INTL_PREFIX (default 00: the digits a dialled
// international number starts with, which stand for "+") and
// HELLO_DIAL_COUNTRY_CODE (default unset: the country code, such as 41 or
// +41, that a number with the trunk prefix 0 belongs to; unset leaves such
// a number national).
func (r *reader) dialing() phonebook.Dialing {
	d := phonebook.Dialing{
		IntlPrefix:  r.optional("HELLO_DIAL_INTL_PREFIX", "00"),
		CountryCode: strings.TrimPrefix(r.getenv("HELLO_DIAL_COUNTRY_CODE"), "+"),
	}
	if !digitsRe.MatchString(d.IntlPrefix) || len(d.IntlPrefix) > 4 {
		r.fail("HELLO_DIAL_INTL_PREFIX", errors.New("must be 1-4 digits such as 00 or 011"))
	}
	if d.CountryCode != "" && (!digitsRe.MatchString(d.CountryCode) || len(d.CountryCode) > 3 || d.CountryCode[0] == '0') {
		r.fail("HELLO_DIAL_COUNTRY_CODE", errors.New("must be a country calling code of 1-3 digits such as 41 or +41"))
	}
	return d
}

// ldapBaseRe is the shape of the base DN: dc=, o= or ou= components.
var ldapBaseRe = regexp.MustCompile(`^(?:(?:dc|o|ou)=[A-Za-z0-9][A-Za-z0-9 _.-]{0,62})(?:,(?:dc|o|ou)=[A-Za-z0-9][A-Za-z0-9 _.-]{0,62}){0,7}$`)

// ldap reads the HELLO_LDAP_* settings.
func (r *reader) ldap() LDAP {
	l := LDAP{
		Enabled:      r.boolean("HELLO_LDAP_ENABLED"),
		Addr:         r.optional("HELLO_LDAP_ADDR", ":636"),
		StartTLSAddr: r.getenv("HELLO_LDAP_STARTTLS_ADDR"),
		Base:         r.optional("HELLO_LDAP_BASE", "dc=hello,dc=local"),
		Anon:         r.boolean("HELLO_LDAP_ANON"),
		TLSCert:      r.getenv("HELLO_LDAP_TLS_CERT"),
		TLSKey:       r.getenv("HELLO_LDAP_TLS_KEY"),
		PublicPort:   r.port("HELLO_LDAP_PUBLIC_PORT", 636),
	}
	if !ldapBaseRe.MatchString(l.Base) {
		r.fail("HELLO_LDAP_BASE", errors.New("must be a DN of dc=, o= or ou= components such as dc=hello,dc=local"))
	}
	r.hostPort("HELLO_LDAP_ADDR", l.Addr)
	if l.StartTLSAddr != "" {
		r.hostPort("HELLO_LDAP_STARTTLS_ADDR", l.StartTLSAddr)
	}
	if !l.Enabled {
		return l
	}
	if l.TLSCert == "" || l.TLSKey == "" {
		r.fail("HELLO_LDAP_TLS_CERT", errors.New("HELLO_LDAP_TLS_CERT and HELLO_LDAP_TLS_KEY are required when LDAP is enabled: plain LDAP is never served"))
	} else if _, err := tls.LoadX509KeyPair(l.TLSCert, l.TLSKey); err != nil {
		r.fail("HELLO_LDAP_TLS_CERT", errors.New("the certificate and key do not load as a pair"))
	}
	return l
}

// prov reads the HELLO_PROV_* settings.
func (r *reader) prov() Prov {
	p := Prov{
		Addr:               r.optional("HELLO_PROV_ADDR", ":8083"),
		SIPServer:          r.optional("HELLO_PROV_SIP_SERVER", r.getenv("HELLO_SIP_ADVERTISED_ADDR")),
		SIPTLSServer:       r.getenv("HELLO_PROV_SIP_TLS_SERVER"),
		SIPTLSModels:       r.tlsModels("HELLO_PROV_SIP_TLS_MODELS", "grandstream:WP"),
		SIPBackupServers:   r.hostPorts("HELLO_PROV_SIP_BACKUP_SERVERS", 2),
		SIPSRV:             r.getenv("HELLO_PROV_SIP_SRV"),
		SIPTCPModels:       r.tlsModels("HELLO_PROV_SIP_TCP_MODELS", ""),
		TrustedProxies:     r.prefixes("HELLO_PROV_TRUSTED_PROXIES"),
		TokenGrace:         r.days("HELLO_PROV_TOKEN_GRACE", 7*24*time.Hour),
		DSCPSIP:            r.dscp("HELLO_DSCP_SIP", DefaultDSCPSIP),
		DSCPRTP:            r.dscp("HELLO_DSCP_RTP", DefaultDSCPRTP),
		Resync:             r.days("HELLO_PROV_RESYNC", 24*time.Hour),
		BookRefresh:        r.days("HELLO_PROV_BOOK_REFRESH", 15*time.Minute),
		Timezone:           r.optional("HELLO_PROV_TIMEZONE", "UTC"),
		NTP:                r.optional("HELLO_PROV_NTP", "pool.ntp.org"),
		AuditRetention:     r.days("HELLO_PROV_AUDIT_RETENTION", 90*24*time.Hour),
		RateIPPerMin:       r.positiveInt("HELLO_PROV_RATE_IP_PER_MIN", 60),
		RateDeniedPer10Min: r.positiveInt("HELLO_PROV_RATE_DENIED_PER_10MIN", 10),
		RatePhonePerHour:   r.positiveInt("HELLO_PROV_RATE_PHONE_PER_HOUR", 30),
		CACert:             r.getenv("HELLO_PROV_CA_CERT"),
		TLSCert:            r.getenv("HELLO_PROV_TLS_CERT"),
		TLSKey:             r.getenv("HELLO_PROV_TLS_KEY"),
		BootCIDRs:          r.prefixes("HELLO_PROV_BOOT_CIDRS"),
		AutoResync:         r.boolean("HELLO_PROV_AUTO_RESYNC"),
		SCEP:               r.booleanDefault("HELLO_SCEP", true),
		RTCPXR:             r.boolean("HELLO_PROV_RTCPXR"),
	}
	minExp := r.duration("HELLO_SIP_REGISTER_MIN_EXPIRES", 60*time.Second)
	p.RegisterExpiry = r.duration("HELLO_SIP_REGISTER_MAX_EXPIRES", time.Hour)
	if p.RegisterExpiry < time.Second {
		r.fail("HELLO_SIP_REGISTER_MAX_EXPIRES", errors.New("must be at least 1s"))
	} else if minExp > p.RegisterExpiry {
		r.fail("HELLO_SIP_REGISTER_MIN_EXPIRES", errors.New("must not exceed HELLO_SIP_REGISTER_MAX_EXPIRES"))
	}
	r.hostPort("HELLO_PROV_ADDR", p.Addr)
	p.PublicURL = r.provPublicURL()
	if p.SIPServer == "" {
		if p.Enabled() {
			r.fail("HELLO_PROV_SIP_SERVER", errors.New("required (or HELLO_SIP_ADVERTISED_ADDR) when provisioning is enabled"))
		}
	} else if host, port, err := net.SplitHostPort(p.SIPServer); err != nil {
		r.fail("HELLO_PROV_SIP_SERVER", err)
	} else if unspecified(host) {
		r.fail("HELLO_PROV_SIP_SERVER", errors.New("must be an address phones can reach, not unspecified"))
	} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		r.fail("HELLO_PROV_SIP_SERVER", errors.New("must end in a port number"))
	}
	if p.SIPSRV != "" {
		if _, _, err := net.SplitHostPort(p.SIPSRV); err == nil || net.ParseIP(p.SIPSRV) != nil || strings.ContainsAny(p.SIPSRV, " /:@") {
			r.fail("HELLO_PROV_SIP_SRV", errors.New("must be a DNS name without a port"))
		}
	}
	if p.SIPTLSServer != "" {
		if host, port, err := net.SplitHostPort(p.SIPTLSServer); err != nil {
			r.fail("HELLO_PROV_SIP_TLS_SERVER", err)
		} else if unspecified(host) {
			r.fail("HELLO_PROV_SIP_TLS_SERVER", errors.New("must be an address phones can reach, not unspecified"))
		} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			r.fail("HELLO_PROV_SIP_TLS_SERVER", errors.New("must end in a port number"))
		}
	}
	for key, d := range map[string]time.Duration{"HELLO_PROV_TOKEN_GRACE": p.TokenGrace, "HELLO_PROV_AUDIT_RETENTION": p.AuditRetention} {
		if d == 0 {
			r.fail(key, errors.New("must be positive"))
		}
	}
	if p.Resync < time.Minute {
		r.fail("HELLO_PROV_RESYNC", errors.New("must be at least 1m"))
	}
	if p.BookRefresh < time.Minute {
		r.fail("HELLO_PROV_BOOK_REFRESH", errors.New("must be at least 1m"))
	}
	if !tzRe.MatchString(p.Timezone) || strings.Contains(p.Timezone, "..") {
		r.fail("HELLO_PROV_TIMEZONE", errors.New("must be a time zone name such as Europe/Brussels"))
	}
	if !ntpRe.MatchString(p.NTP) {
		r.fail("HELLO_PROV_NTP", errors.New("must be a host name or address"))
	}
	r.provCertificates(p)
	p.Redirect = r.provRedirect()
	return p
}

// provPublicURL reads HELLO_PROV_PUBLIC_URL; nil leaves provisioning off.
func (r *reader) provPublicURL() *url.URL {
	v := r.getenv("HELLO_PROV_PUBLIC_URL")
	if v == "" {
		if r.getenv("HELLO_PROV_ADDR") != "" {
			r.fail("HELLO_PROV_PUBLIC_URL", errors.New("required when HELLO_PROV_ADDR is set"))
		}
		return nil
	}
	u, err := url.Parse(v)
	switch {
	case err != nil || u.Host == "" || u.Hostname() == "":
		r.fail("HELLO_PROV_PUBLIC_URL", errors.New("must be an absolute URL such as https://prov.example.com"))
	case u.Scheme != "https":
		r.fail("HELLO_PROV_PUBLIC_URL", errors.New("must be https: per-device paths refuse plain HTTP"))
	case u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "":
		r.fail("HELLO_PROV_PUBLIC_URL", errors.New("must be scheme and host only, with no path, query or credentials"))
	default:
		u.Path = ""
		return u
	}
	return nil
}

// provCertificates checks the CA file and the listener's TLS pair load.
// No error carries file content.
func (r *reader) provCertificates(p Prov) {
	if p.CACert != "" {
		if b, err := os.ReadFile(p.CACert); err != nil {
			r.fail("HELLO_PROV_CA_CERT", errors.New("cannot read the file"))
		} else if blk, _ := pem.Decode(b); blk == nil {
			r.fail("HELLO_PROV_CA_CERT", errors.New("must be a PEM certificate"))
		} else if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			r.fail("HELLO_PROV_CA_CERT", errors.New("must be a PEM certificate"))
		}
	}
	switch {
	case (p.TLSCert == "") != (p.TLSKey == ""):
		r.fail("HELLO_PROV_TLS_CERT", errors.New("HELLO_PROV_TLS_CERT and HELLO_PROV_TLS_KEY are set together"))
	case p.TLSCert != "":
		if _, err := tls.LoadX509KeyPair(p.TLSCert, p.TLSKey); err != nil {
			r.fail("HELLO_PROV_TLS_CERT", errors.New("HELLO_PROV_TLS_CERT and HELLO_PROV_TLS_KEY must be a readable PEM certificate and its key"))
		}
	}
}

// provRedirect reads the deployment's redirect credentials; a vendor group
// is all set or all empty. Errors name keys, never values.
func (r *reader) provRedirect() ProvRedirect {
	var c ProvRedirect
	groups := []map[string]*string{
		{"HELLO_PROV_SNOM_KEY_ID": &c.SnomKeyID, "HELLO_PROV_SNOM_KEY_SECRET": &c.SnomKeySecret},
		{"HELLO_PROV_YEALINK_KEY": &c.YealinkKey, "HELLO_PROV_YEALINK_SECRET": &c.YealinkSecret},
		{"HELLO_PROV_YMCS_CLIENT_ID": &c.YMCSClientID, "HELLO_PROV_YMCS_CLIENT_SECRET": &c.YMCSClientSecret, "HELLO_PROV_YMCS_REGION": &c.YMCSRegion},
		{
			"HELLO_PROV_GDMS_CLIENT_ID": &c.GDMSClientID, "HELLO_PROV_GDMS_CLIENT_SECRET": &c.GDMSClientSecret,
			"HELLO_PROV_GDMS_USERNAME": &c.GDMSUsername, "HELLO_PROV_GDMS_PASSWORD": &c.GDMSPassword,
			"HELLO_PROV_GDMS_REGION": &c.GDMSRegion, "HELLO_PROV_GDMS_SITE_ID": &c.GDMSSiteID,
		},
	}
	for _, g := range groups {
		var missing []string
		for key, dst := range g {
			*dst = strings.TrimSpace(r.getenv(key))
			if *dst == "" {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 && len(missing) < len(g) {
			slices.Sort(missing)
			for _, key := range missing {
				r.fail(key, errors.New("required with the other keys of its vendor"))
			}
		}
	}
	return c
}

// days reads a duration that also accepts whole days ("7d", "90d").
func (r *reader) days(key string, def time.Duration) time.Duration {
	v := r.getenv(key)
	if n, ok := strings.CutSuffix(v, "d"); ok && v != "d" {
		d, err := strconv.Atoi(n)
		if err != nil || d < 0 || d > 3650 {
			r.fail(key, errors.New("must be a duration such as 24h or a whole number of days such as 7d"))
			return def
		}
		return time.Duration(d) * 24 * time.Hour
	}
	return r.duration(key, def)
}

// LoadSIP reads hello-sip's configuration through getenv.
func LoadSIP(getenv func(string) string) (SIP, error) {
	r := reader{getenv: getenv}
	c := SIP{
		Common:             r.common(":8082"),
		ValkeyAddr:         r.optional("HELLO_VALKEY_ADDR", ""),
		SIPBindAddr:        r.optional("HELLO_SIP_BIND_ADDR", "0.0.0.0:5060"),
		SIPAdvertisedAddr:  r.optional("HELLO_SIP_ADVERTISED_ADDR", ""),
		DatabaseURL:        r.required("HELLO_DATABASE_URL"),
		SIPDomain:          r.required("HELLO_SIP_DOMAIN"),
		NonceSecret:        r.required("HELLO_SIP_NONCE_SECRET"),
		RegisterMinExpires: r.duration("HELLO_SIP_REGISTER_MIN_EXPIRES", 60*time.Second),
		RegisterMaxExpires: r.duration("HELLO_SIP_REGISTER_MAX_EXPIRES", time.Hour),
		RingTimeout:        r.duration("HELLO_SIP_RING_TIMEOUT", 30*time.Second),
		AuthFailLimit:      r.positiveInt("HELLO_SIP_AUTH_FAIL_LIMIT", 10),
		AuthFailWindow:     r.duration("HELLO_SIP_AUTH_FAIL_WINDOW", 5*time.Minute),
		StateTimeout:       r.duration("HELLO_SIP_STATE_TIMEOUT", 200*time.Millisecond),
		MaxCallDuration:    r.duration("HELLO_SIP_MAX_CALL_DURATION", 4*time.Hour),
		PushRate:           r.positiveInt("HELLO_PROV_PUSH_RATE", 20),
	}
	c.IntegrationsAllowedCIDRs = r.allowedCIDRs("HELLO_INTEGRATIONS_ALLOWED_CIDRS")
	c.VoicePromptLanguage = r.optional("HELLO_VOICEMAIL_LANGUAGE", "en")
	c.Timezone = r.optional("HELLO_TIMEZONE", r.optional("HELLO_PROV_TIMEZONE", "UTC"))
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		r.fail("HELLO_TIMEZONE", errors.New("must be a time zone name such as Europe/Brussels"))
	}
	c.Dial = r.dialing()
	c.PageMaxDuration = time.Duration(r.positiveInt("HELLO_PAGE_MAX_SECONDS", 120)) * time.Second
	c.DoorHangup = time.Duration(r.positiveInt("HELLO_DOOR_HANGUP_SECONDS", 3)) * time.Second
	c.SessionExpires = time.Duration(r.seconds("HELLO_SIP_SESSION_EXPIRES_SECONDS", 1800)) * time.Second
	c.SessionMinSE = time.Duration(r.seconds("HELLO_SIP_SESSION_MIN_SE_SECONDS", 90)) * time.Second
	c.MediaDeadAfter = time.Duration(r.seconds("HELLO_MEDIA_DEAD_SECONDS", 60)) * time.Second
	c.SessionTimersTrunks = r.boolean("HELLO_SIP_SESSION_TIMERS_TRUNKS")
	if c.SessionExpires > 0 && c.SessionMinSE > c.SessionExpires {
		r.fail("HELLO_SIP_SESSION_MIN_SE_SECONDS", errors.New("must not exceed HELLO_SIP_SESSION_EXPIRES_SECONDS"))
	}
	c.PageConcurrent = r.positiveInt("HELLO_PAGE_CONCURRENT", 5)
	c.PageFanout = r.positiveInt("HELLO_PAGE_FANOUT", 200)
	c.PageMulticastIface = r.getenv("HELLO_PAGE_MULTICAST_IFACE")
	c.PageMulticastTTL = r.positiveInt("HELLO_PAGE_MULTICAST_TTL", 1)
	c.Fax = r.fax()
	c.RTPPortMin = r.port("HELLO_RTP_PORT_MIN", 20000)
	c.RTPPortMax = r.port("HELLO_RTP_PORT_MAX", 21000)
	c.DSCPSIP = r.dscp("HELLO_DSCP_SIP", DefaultDSCPSIP)
	c.DSCPRTP = r.dscp("HELLO_DSCP_RTP", DefaultDSCPRTP)
	c.MediaForceAnchor = r.getenv("HELLO_MEDIA_FORCE_ANCHOR") == "true"
	c.MediaRecordingNotice = r.getenv("HELLO_MEDIA_RECORDING_NOTICE") != "false"
	c.MediaDTLS = r.getenv("HELLO_MEDIA_DTLS") != "false"
	c.MediaICE = r.getenv("HELLO_MEDIA_ICE") != "false"
	c.MediaAnchorHost = r.optional("HELLO_MEDIA_ANCHOR_HOST", "")
	if c.MediaAnchorHost != "" {
		if ip := net.ParseIP(c.MediaAnchorHost); ip == nil || ip.To4() == nil {
			r.fail("HELLO_MEDIA_ANCHOR_HOST", fmt.Errorf("%q is not an IPv4 address", c.MediaAnchorHost))
		}
	}
	c.MediaWebRTCEnabled = r.boolean("HELLO_MEDIA_WEBRTC_ENABLED")
	c.MediaWebRTCPort = r.port("HELLO_MEDIA_WEBRTC_PORT", 21100)
	c.MediaWebRTCPublicIP = r.optional("HELLO_MEDIA_WEBRTC_PUBLIC_IP", "")
	c.MediaWebRTCAllowCleartextHop = r.boolean("HELLO_MEDIA_WEBRTC_ALLOW_CLEARTEXT_HOP")
	c.VideoEnabled = r.booleanDefault("HELLO_VIDEO_ENABLED", true)
	c.VideoMaxKbps = r.positiveInt("HELLO_VIDEO_MAX_KBPS", 1500)
	c.VideoMaxSessions = r.positiveInt("HELLO_VIDEO_MAX_SESSIONS", 20)
	c.RecordingVideo = r.booleanDefault("HELLO_RECORDING_VIDEO", true)
	c.RecordingVideoSegment = r.duration("HELLO_RECORDING_VIDEO_SEGMENT", 10*time.Second)
	if c.RecordingVideoSegment < time.Second || c.RecordingVideoSegment > time.Minute {
		r.fail("HELLO_RECORDING_VIDEO_SEGMENT", errors.New("must be between 1s and 1m"))
	}
	c.RecordingVideoSegmentBytes = r.positiveInt("HELLO_RECORDING_VIDEO_SEGMENT_BYTES", 4<<20)
	c.RecordingVideoQuotaGB = r.quotaGB()
	if c.MediaWebRTCPublicIP != "" {
		if ip := net.ParseIP(c.MediaWebRTCPublicIP); ip == nil || ip.To4() == nil {
			r.fail("HELLO_MEDIA_WEBRTC_PUBLIC_IP", fmt.Errorf("%q is not an IPv4 address", c.MediaWebRTCPublicIP))
		}
	}
	if c.MediaWebRTCEnabled {
		if c.MediaAnchorHost == "" {
			r.fail("HELLO_MEDIA_WEBRTC_ENABLED", errors.New("needs HELLO_MEDIA_ANCHOR_HOST, the address clients send media to"))
		}
		if c.MediaWebRTCPort >= c.RTPPortMin && c.MediaWebRTCPort <= c.RTPPortMax {
			r.fail("HELLO_MEDIA_WEBRTC_PORT", errors.New("must lie outside HELLO_RTP_PORT_MIN to HELLO_RTP_PORT_MAX"))
		}
	}
	if c.MaxCallDuration == 0 {
		r.fail("HELLO_SIP_MAX_CALL_DURATION", errors.New("must be positive"))
	}
	c.Database = r.database(c.DatabaseURL)
	c.ValkeyAddr, c.ValkeySentinels, c.ValkeyMaster = r.valkey()
	c.ClientAuthKey = r.clientKey("HELLO_CLIENT_AUTH_KEY")
	c.ClientAuthKeyPrevious = r.clientKey("HELLO_CLIENT_AUTH_KEY_PREVIOUS")
	if c.ClientAuthKeyPrevious != "" && c.ClientAuthKey == "" {
		r.fail("HELLO_CLIENT_AUTH_KEY_PREVIOUS", errors.New("needs HELLO_CLIENT_AUTH_KEY"))
	}
	c.MaxContacts = r.positiveInt("HELLO_SIP_MAX_CONTACTS", 10)
	c.SecretKey = r.secretKey()
	r.minio(&c.MinioEndpoint, &c.MinioAccessKey, &c.MinioSecretKey, &c.MinioSecure)
	c.TrustedProxies = r.prefixes("HELLO_SIP_TRUSTED_PROXIES")
	c.SIPTLSAddr = r.optional("HELLO_SIP_TLS_ADDR", "")
	c.SIPTLSCert = r.optional("HELLO_SIP_TLS_CERT", "")
	c.SIPTLSKey = r.optional("HELLO_SIP_TLS_KEY", "")
	c.SIPTLSCA = r.optional("HELLO_SIP_TLS_CA", "")
	if c.SIPTLSAddr != "" {
		for k, v := range map[string]string{"HELLO_SIP_TLS_CERT": c.SIPTLSCert, "HELLO_SIP_TLS_KEY": c.SIPTLSKey, "HELLO_SIP_TLS_CA": c.SIPTLSCA} {
			if v == "" {
				r.fail(k, errors.New("is required with HELLO_SIP_TLS_ADDR"))
			}
		}
	}
	c.DrainTimeout = r.duration("HELLO_DRAIN_TIMEOUT", 2*time.Hour)
	if c.DrainTimeout == 0 {
		r.fail("HELLO_DRAIN_TIMEOUT", errors.New("must be positive"))
	}
	c.RolloutWait = r.duration("HELLO_ROLLOUT_WAIT", 0)
	c.MemberHeartbeat = r.duration("HELLO_MEMBER_HEARTBEAT", time.Second)
	c.HATakeoverEnabled = r.getenv("HELLO_HA_TAKEOVER_ENABLED") != "false"
	c.HATakeoverPoll = r.duration("HELLO_HA_TAKEOVER_POLL", time.Second)
	c.HATakeoverJitter = r.duration("HELLO_HA_TAKEOVER_JITTER", 500*time.Millisecond)
	switch {
	case c.MemberHeartbeat == 0:
		r.fail("HELLO_MEMBER_HEARTBEAT", errors.New("must be positive"))
	case c.MemberHeartbeat > cluster.TTL/3:
		// Three heartbeats worst-case marks a live node OFFLINE; three
		// heartbeats must fit in the record TTL.
		r.fail("HELLO_MEMBER_HEARTBEAT", fmt.Errorf("must not exceed %s (a third of the membership TTL)", cluster.TTL/3))
	}
	if c.HATakeoverPoll <= 0 {
		r.fail("HELLO_HA_TAKEOVER_POLL", errors.New("must be positive"))
	}
	if c.NonceSecret != "" && len(c.NonceSecret) < 32 {
		r.fail("HELLO_SIP_NONCE_SECRET", errors.New("must be at least 32 bytes"))
	}
	if c.RegisterMinExpires > c.RegisterMaxExpires {
		r.fail("HELLO_SIP_REGISTER_MIN_EXPIRES", errors.New("must not exceed HELLO_SIP_REGISTER_MAX_EXPIRES"))
	}
	if c.RTPPortMin > c.RTPPortMax {
		r.fail("HELLO_RTP_PORT_MIN", errors.New("must not exceed HELLO_RTP_PORT_MAX"))
	}
	// A range too small for even one relay (a relay needs two sockets) is
	// refused at startup; anchored calls would fall back to direct forever.
	if c.RTPPortMax-c.RTPPortMin+1 < 2 {
		r.fail("HELLO_RTP_PORT_MIN", errors.New("the range must hold at least two ports"))
	}
	bindHost, err := splitHost(c.SIPBindAddr)
	if err != nil {
		r.fail("HELLO_SIP_BIND_ADDR", err)
	}
	if c.SIPAdvertisedAddr == "" {
		if err == nil && unspecified(bindHost) {
			r.fail("HELLO_SIP_ADVERTISED_ADDR", errors.New("required when HELLO_SIP_BIND_ADDR is an unspecified address"))
		}
		c.SIPAdvertisedAddr = c.SIPBindAddr
	} else if host, err := splitHost(c.SIPAdvertisedAddr); err != nil {
		r.fail("HELLO_SIP_ADVERTISED_ADDR", err)
	} else if unspecified(host) {
		r.fail("HELLO_SIP_ADVERTISED_ADDR", errors.New("must be a reachable address, not unspecified"))
	}
	return c, r.err()
}

func splitHost(hostport string) (string, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err == nil && port == "" {
		err = errors.New("missing port")
	}
	return host, err
}

func unspecified(host string) bool {
	return host == "" || net.ParseIP(host).IsUnspecified()
}

type reader struct {
	getenv func(string) string
	errs   []error
}

func (r *reader) fail(key string, err error) {
	r.errs = append(r.errs, fmt.Errorf("%s: %w", key, err))
}

func (r *reader) err() error { return errors.Join(r.errs...) }

func (r *reader) required(key string) string {
	v := r.getenv(key)
	if v == "" {
		r.fail(key, errors.New("required"))
	}
	return v
}

func (r *reader) optional(key, def string) string {
	if v := r.getenv(key); v != "" {
		return v
	}
	return def
}

func (r *reader) duration(key string, def time.Duration) time.Duration {
	v := r.getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.fail(key, err)
	} else if d < 0 {
		r.fail(key, errors.New("must not be negative"))
	}
	return d
}

// database parses a DSN; pgx's redaction of parse errors is best effort, so
// none of the input is echoed back.
func (r *reader) database(dsn string) *pgx.ConnConfig {
	if dsn == "" {
		return nil
	}
	db, err := pgx.ParseConfig(dsn)
	if err != nil {
		r.fail("HELLO_DATABASE_URL", errors.New("malformed connection string"))
	}
	return db
}

// valkey reads either HELLO_VALKEY_ADDR or HELLO_VALKEY_SENTINELS with
// HELLO_VALKEY_MASTER; exactly one topology must be configured.
func (r *reader) valkey() (addr string, sentinels []string, master string) {
	addr = r.getenv("HELLO_VALKEY_ADDR")
	if s := r.getenv("HELLO_VALKEY_SENTINELS"); s != "" {
		for _, a := range strings.Split(s, ",") {
			a = strings.TrimSpace(a)
			if a == "" {
				r.fail("HELLO_VALKEY_SENTINELS", errors.New("empty entry"))
				continue
			}
			r.hostPort("HELLO_VALKEY_SENTINELS", a)
			sentinels = append(sentinels, a)
		}
	}
	master = r.getenv("HELLO_VALKEY_MASTER")
	switch {
	case addr != "" && len(sentinels) > 0:
		r.fail("HELLO_VALKEY_ADDR", errors.New("set either HELLO_VALKEY_ADDR or HELLO_VALKEY_SENTINELS, not both"))
	case len(sentinels) > 0 && master == "":
		r.fail("HELLO_VALKEY_MASTER", errors.New("required with HELLO_VALKEY_SENTINELS"))
	case len(sentinels) == 0 && master != "":
		r.fail("HELLO_VALKEY_SENTINELS", errors.New("required with HELLO_VALKEY_MASTER"))
	case addr == "" && len(sentinels) == 0:
		r.fail("HELLO_VALKEY_ADDR", errors.New("required (or HELLO_VALKEY_SENTINELS with HELLO_VALKEY_MASTER)"))
	default:
		r.hostPort("HELLO_VALKEY_ADDR", addr)
	}
	return addr, sentinels, master
}

// defaultAllowedCIDRs are the private ranges webhooks may reach unless the
// administrator says otherwise: RFC 1918 only.
const defaultAllowedCIDRs = "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"

// allowedCIDRs reads the private ranges outbound integrations may reach: a
// comma-separated list inside the private ranges, "none" for no range, the
// RFC 1918 ranges when unset. A range that overlaps loopback, link-local or
// multicast space (the cloud metadata address) is refused at start-up.
func (r *reader) allowedCIDRs(key string) []netip.Prefix {
	v := strings.TrimSpace(r.getenv(key))
	switch strings.ToLower(v) {
	case "none":
		return nil
	case "":
		v = defaultAllowedCIDRs
	}
	out, err := safehttp.ParseAllow(v)
	if err != nil {
		r.fail(key, err)
		return nil
	}
	return out
}

// prefixes reads a comma-separated CIDR list.
func (r *reader) prefixes(key string) []netip.Prefix {
	v := r.getenv(key)
	if v == "" {
		return nil
	}
	var out []netip.Prefix
	for _, s := range strings.Split(v, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			r.fail(key, fmt.Errorf("%q is not a CIDR", strings.TrimSpace(s)))
			continue
		}
		if p.Bits() == 0 {
			// A /0 trusts every source: anyone could forge X-Hello-Client.
			r.fail(key, fmt.Errorf("%q trusts every address; list the balancers", p))
			continue
		}
		out = append(out, p.Masked())
	}
	return out
}

// minio reads the voicemail object-store settings; the endpoint is
// required for both services, and the keys with it.
func (r *reader) minio(endpoint, access, secret *string, secure *bool) {
	*endpoint = r.required("MINIO_ENDPOINT")
	if *endpoint != "" {
		*access = r.required("MINIO_ACCESS_KEY")
		*secret = r.required("MINIO_SECRET_KEY")
		*secure = r.getenv("MINIO_SECURE") != "false"
	}
}

// smtpPort reads SMTP_PORT.
func (r *reader) smtpPort() int {
	v := r.getenv("SMTP_PORT")
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		r.fail("SMTP_PORT", errors.New("must be a port number"))
		return 0
	}
	return n
}

// secretKey reads HELLO_SECRET_KEY and checks it is 32 bytes of base64
// without ever echoing it.
func (r *reader) secretKey() string {
	k := r.required("HELLO_SECRET_KEY")
	if k == "" {
		return k
	}
	if _, err := secret.New(k); err != nil {
		r.fail("HELLO_SECRET_KEY", err)
		return k
	}
	// A placeholder key (all zero bytes) passes the shape check but protects
	// nothing; refuse it rather than seal trunk passwords under it.
	if raw, err := base64.StdEncoding.DecodeString(k); err == nil && !slices.ContainsFunc(raw, func(b byte) bool { return b != 0 }) {
		r.fail("HELLO_SECRET_KEY", errors.New("must not be all zero bytes; generate one with: openssl rand -base64 32"))
	}
	return k
}

func (r *reader) hostPort(key, v string) {
	if v == "" {
		return
	}
	if _, err := splitHost(v); err != nil {
		r.fail(key, err)
	}
}

// hostPorts reads a comma separated list of host:port addresses phones can
// reach, at most max of them.
func (r *reader) hostPorts(key string, max int) []string {
	v := r.getenv(key)
	if v == "" {
		return nil
	}
	var out []string
	for _, a := range strings.Split(v, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		host, port, err := net.SplitHostPort(a)
		switch n, perr := strconv.Atoi(port); {
		case err != nil:
			r.fail(key, err)
		case unspecified(host):
			r.fail(key, errors.New("must be addresses phones can reach, not unspecified"))
		case perr != nil || n < 1 || n > 65535:
			r.fail(key, errors.New("each address must end in a port number"))
		}
		out = append(out, a)
	}
	if len(out) > max {
		r.fail(key, fmt.Errorf("at most %d addresses", max))
	}
	return out
}

// port reads a UDP port number setting (1-65535).
func (r *reader) port(key string, def int) int {
	v := r.getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		r.fail(key, errors.New("must be a port number"))
		return def
	}
	return n
}

// Default DSCP values (spec phone-feature-parity S-21): SIP signalling CS3,
// RTP EF.
const (
	DefaultDSCPSIP = 26
	DefaultDSCPRTP = 46
)

// dscp reads a DSCP value, 0 to 63.
func (r *reader) dscp(key string, def int) int {
	v := r.getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 63 {
		r.fail(key, errors.New("must be a DSCP value from 0 to 63"))
		return def
	}
	return n
}

func (r *reader) positiveInt(key string, def int) int {
	v := r.getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		r.fail(key, errors.New("must be a positive integer"))
	}
	return n
}

// quotaGB reads HELLO_RECORDING_VIDEO_QUOTA_GB: whole gigabytes, 0 for no limit.
func (r *reader) quotaGB() int {
	v := r.getenv("HELLO_RECORDING_VIDEO_QUOTA_GB")
	if v == "" {
		return 200
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		r.fail("HELLO_RECORDING_VIDEO_QUOTA_GB", errors.New("must be a whole number of gigabytes, 0 for no limit"))
	}
	return n
}

// seconds reads a whole number of seconds, 0 included (the setting is off).
func (r *reader) seconds(key string, def int) int {
	v := r.getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 86400 {
		r.fail(key, errors.New("must be a whole number of seconds from 0 to 86400"))
		return def
	}
	return n
}

// nodeIDRe is the shape of a HELLO_NODE_ID: the same shape the cluster API
// accepts in /api/v1/cluster/nodes/{id} paths. A node whose ID does not fit
// could publish membership and become READY while every drain/undrain URL
// for it was rejected, so it is refused at startup instead.
var nodeIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func (r *reader) common(defaultHTTP string) Common {
	c := Common{
		NodeID:          r.required("HELLO_NODE_ID"),
		HTTPAddr:        r.optional("HELLO_HTTP_ADDR", defaultHTTP),
		ShutdownTimeout: r.duration("HELLO_SHUTDOWN_TIMEOUT", 30*time.Second),
		DrainDelay:      r.duration("HELLO_DRAIN_DELAY", 5*time.Second),
	}
	if !nodeIDRe.MatchString(c.NodeID) {
		r.fail("HELLO_NODE_ID", errors.New(`must be 1-64 characters of letters, digits, dots, underscores or dashes`))
	}
	if err := c.LogLevel.UnmarshalText([]byte(r.optional("HELLO_LOG_LEVEL", "info"))); err != nil {
		r.fail("HELLO_LOG_LEVEL", err)
	}
	return c
}

// Fax is the settings of the fax feature (pbx-gaps S-15 to S-17), read by
// hello-control and hello-sip. The fax engine itself, hello-fax, reads its
// own listen and port settings.
type Fax struct {
	// Enabled (HELLO_FAX_ENABLED, default false) turns the feature on. Off,
	// fax calls are answered 488 and the API refuses to queue a fax.
	Enabled bool
	// Addr (HELLO_FAX_ADDR) is the host:port of hello-fax's control API; the
	// host is also where hello-sip relays the fax media.
	Addr string
	// Token (HELLO_FAX_TOKEN) is the bearer token hello-fax requires; empty
	// sends none.
	Token string
	// RetentionDays (HELLO_FAX_RETENTION_DAYS, default 90, 1 to 3650) is how
	// long a fax is kept.
	RetentionDays int
}

// fax reads the HELLO_FAX_* settings.
func (r *reader) fax() Fax {
	f := Fax{
		Enabled: r.boolean("HELLO_FAX_ENABLED"), Addr: r.optional("HELLO_FAX_ADDR", ""),
		Token: r.optional("HELLO_FAX_TOKEN", ""), RetentionDays: r.positiveInt("HELLO_FAX_RETENTION_DAYS", 90),
	}
	if f.RetentionDays > 3650 {
		r.fail("HELLO_FAX_RETENTION_DAYS", errors.New("must be between 1 and 3650"))
	}
	if f.Enabled && f.Addr == "" {
		r.fail("HELLO_FAX_ADDR", errors.New("is required when HELLO_FAX_ENABLED is true"))
	}
	r.hostPort("HELLO_FAX_ADDR", f.Addr)
	return f
}
