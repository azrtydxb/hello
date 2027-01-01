package config

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// env layers m over a complete valid environment for both services, so a
// test only states the keys it is about; an empty value in m unsets a key.
func env(m map[string]string) func(string) string {
	base := map[string]string{
		"HELLO_NODE_ID": "n1", "HELLO_DATABASE_URL": "postgres://db/hello", "HELLO_VALKEY_ADDR": "v:6379",
		"HELLO_SIP_DOMAIN": "hello.test", "HELLO_SIP_NONCE_SECRET": strings.Repeat("k", 32),
		"HELLO_SIP_ADVERTISED_ADDR": "10.0.0.5:5060",
		"HELLO_SECRET_KEY":          base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32))),
		"MINIO_ENDPOINT":            "minio:9000",
		"MINIO_ACCESS_KEY":          "hello-minio",
		"MINIO_SECRET_KEY":          "hello-minio-" + "secret",
	}
	return func(k string) string {
		if v, ok := m[k]; ok {
			return v
		}
		return base[k]
	}
}

func TestLoadMissingRequired(t *testing.T) {
	for _, key := range []string{"HELLO_NODE_ID", "HELLO_DATABASE_URL", "HELLO_VALKEY_ADDR", "HELLO_SIP_DOMAIN"} {
		if _, err := LoadControl(env(map[string]string{key: ""})); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("control without %s: want error naming it, got %v", key, err)
		}
	}
	for _, key := range []string{"HELLO_NODE_ID", "HELLO_DATABASE_URL", "HELLO_VALKEY_ADDR", "HELLO_SIP_DOMAIN", "HELLO_SIP_NONCE_SECRET"} {
		if _, err := LoadSIP(env(map[string]string{key: ""})); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("sip without %s: want error naming it, got %v", key, err)
		}
	}
	if _, err := LoadSIP(env(map[string]string{"HELLO_SIP_NONCE_SECRET": "short"})); err == nil || !strings.Contains(err.Error(), "HELLO_SIP_NONCE_SECRET") {
		t.Fatalf("short nonce secret accepted: %v", err)
	}
}

func TestLoadMigrateOnStart(t *testing.T) {
	for v, want := range map[string]bool{"": false, "false": false, "true": true} {
		c, err := LoadControl(env(map[string]string{"HELLO_MIGRATE_ON_START": v}))
		if err != nil || c.MigrateOnStart != want {
			t.Errorf("%q: got %v, %v, want %v", v, c.MigrateOnStart, err, want)
		}
	}
	if _, err := LoadControl(env(map[string]string{"HELLO_MIGRATE_ON_START": "yes"})); err == nil || !strings.Contains(err.Error(), "HELLO_MIGRATE_ON_START") {
		t.Errorf("malformed value: want error naming the key, got %v", err)
	}
}

func TestLoadBadDuration(t *testing.T) {
	for _, v := range []string{"30", "-1s"} {
		_, err := LoadControl(env(map[string]string{
			"HELLO_NODE_ID": "c1", "HELLO_DATABASE_URL": "postgres://x", "HELLO_SHUTDOWN_TIMEOUT": v,
		}))
		if err == nil || !strings.Contains(err.Error(), "HELLO_SHUTDOWN_TIMEOUT") {
			t.Fatalf("%q: want error naming HELLO_SHUTDOWN_TIMEOUT, got %v", v, err)
		}
	}
}

// TestNodeIDShape fails if a HELLO_NODE_ID outside the shape the cluster
// API accepts in /api/v1/cluster/nodes/{id} (1-64 characters of letters,
// digits, dots, underscores, dashes) is accepted: such a node could publish
// membership and become READY while every drain/undrain URL for it was
// rejected. Both services must refuse it.
func TestNodeIDShape(t *testing.T) {
	good := []string{"n1", "hello-sip-1", "a", strings.Repeat("x", 64), "A.b_c-d"}
	for _, id := range good {
		if _, err := LoadControl(env(map[string]string{"HELLO_NODE_ID": id})); err != nil {
			t.Fatalf("control rejected node id %q: %v", id, err)
		}
		if _, err := LoadSIP(env(map[string]string{"HELLO_NODE_ID": id})); err != nil {
			t.Fatalf("sip rejected node id %q: %v", id, err)
		}
	}
	bad := []string{"", "bad id", "bad/id", "bad+id", "x y", strings.Repeat("x", 65), "nö", "🎉"}
	for _, id := range bad {
		if _, err := LoadControl(env(map[string]string{"HELLO_NODE_ID": id})); err == nil || !strings.Contains(err.Error(), "HELLO_NODE_ID") {
			t.Fatalf("control accepted node id %q: %v", id, err)
		}
		if _, err := LoadSIP(env(map[string]string{"HELLO_NODE_ID": id})); err == nil || !strings.Contains(err.Error(), "HELLO_NODE_ID") {
			t.Fatalf("sip accepted node id %q: %v", id, err)
		}
	}
}

func TestLoadUnspecifiedAdvertise(t *testing.T) {
	base := map[string]string{"HELLO_SIP_ADVERTISED_ADDR": ""}
	for _, bind := range []string{"", "0.0.0.0:5060", "[::]:5060", ":5060"} {
		base["HELLO_SIP_BIND_ADDR"] = bind
		_, err := LoadSIP(env(base))
		if err == nil || !strings.Contains(err.Error(), "HELLO_SIP_ADVERTISED_ADDR") {
			t.Fatalf("bind %q: want error naming HELLO_SIP_ADVERTISED_ADDR, got %v", bind, err)
		}
	}
	for _, bad := range []map[string]string{
		{"HELLO_SIP_BIND_ADDR": "garbage", "HELLO_SIP_ADVERTISED_ADDR": "10.0.0.5:5060"},
		{"HELLO_SIP_BIND_ADDR": "0.0.0.0:5060", "HELLO_SIP_ADVERTISED_ADDR": "0.0.0.0:5060"},
		{"HELLO_SIP_BIND_ADDR": "0.0.0.0:5060", "HELLO_SIP_ADVERTISED_ADDR": "sip.example.com"},
	} {
		if _, err := LoadSIP(env(bad)); err == nil {
			t.Fatalf("%v: want error, got nil", bad)
		}
	}
	base["HELLO_SIP_BIND_ADDR"] = "10.0.0.5:5060"
	c, err := LoadSIP(env(base))
	if err != nil || c.SIPAdvertisedAddr != "10.0.0.5:5060" {
		t.Fatalf("specific bind should default advertised: %+v %v", c, err)
	}
}

func TestLoadMalformedDatabaseURL(t *testing.T) {
	_, err := LoadControl(env(map[string]string{
		"HELLO_NODE_ID": "c1", "HELLO_DATABASE_URL": "postgres://u:s3cret@db:notaport/x",
	}))
	if err == nil || !strings.Contains(err.Error(), "HELLO_DATABASE_URL") {
		t.Fatalf("want error naming HELLO_DATABASE_URL, got %v", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks the password: %v", err)
	}
}

func TestLoadMalformedValkeyAddr(t *testing.T) {
	_, err := LoadSIP(env(map[string]string{
		"HELLO_VALKEY_ADDR": "valkey",
	}))
	if err == nil || !strings.Contains(err.Error(), "HELLO_VALKEY_ADDR") {
		t.Fatalf("want error naming HELLO_VALKEY_ADDR, got %v", err)
	}
}

func TestLoadSecretKey(t *testing.T) {
	urlSafe33 := base64.URLEncoding.EncodeToString(append(bytes.Repeat([]byte{0xfb}, 32), 0xff)) // 33 bytes, '-' and '_'
	zero := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, bad := range []string{"", "not-base64!", base64.StdEncoding.EncodeToString([]byte("short")), urlSafe33, zero} {
		_, errC := LoadControl(env(map[string]string{"HELLO_SECRET_KEY": bad}))
		_, errS := LoadSIP(env(map[string]string{"HELLO_SECRET_KEY": bad}))
		for _, err := range []error{errC, errS} {
			if err == nil || !strings.Contains(err.Error(), "HELLO_SECRET_KEY") {
				t.Fatalf("secret key %q accepted: %v", bad, err)
			}
			if bad != "" && strings.Contains(err.Error(), bad) {
				t.Fatalf("error echoes the key: %v", err)
			}
		}
	}
}

func TestLoadZeroSessionTTL(t *testing.T) {
	if _, err := LoadControl(env(map[string]string{"HELLO_SESSION_TTL": "0s"})); err == nil || !strings.Contains(err.Error(), "HELLO_SESSION_TTL") {
		t.Fatalf("zero session TTL accepted: %v", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := LoadControl(env(map[string]string{"HELLO_NODE_ID": "c1", "HELLO_DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8081" || c.ShutdownTimeout.Seconds() != 30 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

// TestLoadMaxCallDuration fails if HELLO_SIP_MAX_CALL_DURATION does not
// default to 4h, parse, or reject zero and junk.
func TestLoadMaxCallDuration(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil || c.MaxCallDuration != 4*time.Hour {
		t.Fatalf("default = %v, %v; want 4h", c.MaxCallDuration, err)
	}
	if c, err := LoadSIP(env(map[string]string{"HELLO_SIP_MAX_CALL_DURATION": "90m"})); err != nil || c.MaxCallDuration != 90*time.Minute {
		t.Fatalf("90m = %v, %v", c.MaxCallDuration, err)
	}
	for _, bad := range []string{"0s", "-1h", "forever"} {
		if _, err := LoadSIP(env(map[string]string{"HELLO_SIP_MAX_CALL_DURATION": bad})); err == nil || !strings.Contains(err.Error(), "HELLO_SIP_MAX_CALL_DURATION") {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
}

// TestLoadSessionTimers fails if the session timer and dead-media settings
// do not default to 1800 s, 90 s and 60 s, parse whole seconds, accept 0 as
// off, or accept a Min-SE above the interval or junk.
func TestLoadSessionTimers(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil || c.SessionExpires != 1800*time.Second || c.SessionMinSE != 90*time.Second || c.MediaDeadAfter != 60*time.Second {
		t.Fatalf("defaults = %v %v %v, %v", c.SessionExpires, c.SessionMinSE, c.MediaDeadAfter, err)
	}
	c, err = LoadSIP(env(map[string]string{
		"HELLO_SIP_SESSION_EXPIRES_SECONDS": "0", "HELLO_SIP_SESSION_MIN_SE_SECONDS": "500", "HELLO_MEDIA_DEAD_SECONDS": "0"}))
	if err != nil || c.SessionExpires != 0 || c.MediaDeadAfter != 0 {
		t.Fatalf("zero = %v %v, %v; want both off", c.SessionExpires, c.MediaDeadAfter, err)
	}
	for key, bad := range map[string]string{
		"HELLO_SIP_SESSION_EXPIRES_SECONDS": "-1", "HELLO_MEDIA_DEAD_SECONDS": "soon", "HELLO_SIP_SESSION_MIN_SE_SECONDS": "5000"} {
		if _, err := LoadSIP(env(map[string]string{key: bad})); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s=%q accepted: %v", key, bad, err)
		}
	}
}

// TestLoadValkeyTopology fails if both or neither Valkey topologies are
// accepted, if Sentinel mode lacks its master, or if a valid Sentinel list
// is not parsed.
func TestLoadValkeyTopology(t *testing.T) {
	for _, bad := range []map[string]string{
		{"HELLO_VALKEY_ADDR": ""},
		{"HELLO_VALKEY_SENTINELS": "s1:26379", "HELLO_VALKEY_MASTER": "hello"}, // plus the base ADDR: both
		{"HELLO_VALKEY_ADDR": "", "HELLO_VALKEY_SENTINELS": "s1:26379"},
		{"HELLO_VALKEY_ADDR": "", "HELLO_VALKEY_MASTER": "hello"},
		{"HELLO_VALKEY_ADDR": "", "HELLO_VALKEY_SENTINELS": "nope", "HELLO_VALKEY_MASTER": "hello"},
	} {
		if _, err := LoadSIP(env(bad)); err == nil {
			t.Fatalf("%v accepted", bad)
		}
		if _, err := LoadControl(env(bad)); err == nil {
			t.Fatalf("control: %v accepted", bad)
		}
	}
	c, err := LoadSIP(env(map[string]string{"HELLO_VALKEY_ADDR": "", "HELLO_VALKEY_SENTINELS": "s1:26379, s2:26379", "HELLO_VALKEY_MASTER": "hello"}))
	if err != nil || len(c.ValkeySentinels) != 2 || c.ValkeySentinels[1] != "s2:26379" || c.ValkeyMaster != "hello" {
		t.Fatalf("sentinel config = %+v, %v", c, err)
	}
}

// TestLoadTrustedProxies fails if a malformed CIDR is accepted or a valid
// list is not parsed and masked.
func TestLoadTrustedProxies(t *testing.T) {
	if _, err := LoadSIP(env(map[string]string{"HELLO_SIP_TRUSTED_PROXIES": "10.0.0.0/8,garbage"})); err == nil || !strings.Contains(err.Error(), "HELLO_SIP_TRUSTED_PROXIES") {
		t.Fatalf("malformed proxy CIDR accepted: %v", err)
	}
	c, err := LoadSIP(env(map[string]string{"HELLO_SIP_TRUSTED_PROXIES": "172.20.0.7/32, 10.1.2.3/16"}))
	if err != nil || len(c.TrustedProxies) != 2 || c.TrustedProxies[1].String() != "10.1.0.0/16" {
		t.Fatalf("trusted proxies = %v, %v", c.TrustedProxies, err)
	}
	if c.DrainTimeout != 2*time.Hour || c.MemberHeartbeat != time.Second {
		t.Fatalf("defaults = %s %s", c.DrainTimeout, c.MemberHeartbeat)
	}
}

// TestLoadHAValues fails if a zero, negative or malformed drain timeout or
// member heartbeat is accepted, if a heartbeat longer than a third of the
// membership TTL is accepted, if an empty Sentinel entry (a trailing comma)
// is accepted, or if a /0 trusted proxy is accepted.
func TestLoadHAValues(t *testing.T) {
	for _, tc := range []struct{ key, val string }{
		{"HELLO_DRAIN_TIMEOUT", "0"},
		{"HELLO_DRAIN_TIMEOUT", "0s"},
		{"HELLO_DRAIN_TIMEOUT", "-1m"},
		{"HELLO_DRAIN_TIMEOUT", "soon"},
		{"HELLO_MEMBER_HEARTBEAT", "0"},
		{"HELLO_MEMBER_HEARTBEAT", "-5s"},
		{"HELLO_MEMBER_HEARTBEAT", "often"},
		{"HELLO_MEMBER_HEARTBEAT", "1334ms"},
		{"HELLO_MEMBER_HEARTBEAT", "5s"},
		{"HELLO_SIP_TRUSTED_PROXIES", "0.0.0.0/0"},
		{"HELLO_SIP_TRUSTED_PROXIES", "10.0.0.0/8,::/0"},
		{"HELLO_SIP_TRUSTED_PROXIES", "10.0.0.0/8,"},
		{"HELLO_HA_TAKEOVER_POLL", "0"},
		{"HELLO_HA_TAKEOVER_POLL", "-1s"},
		{"HELLO_HA_TAKEOVER_POLL", "later"},
	} {
		if _, err := LoadSIP(env(map[string]string{tc.key: tc.val})); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s=%q: want error naming it, got %v", tc.key, tc.val, err)
		}
	}
	for _, v := range []string{"s1:26379,", ",s1:26379", "s1:26379,,s2:26379", " , "} {
		e := env(map[string]string{"HELLO_VALKEY_ADDR": "", "HELLO_VALKEY_SENTINELS": v, "HELLO_VALKEY_MASTER": "hello"})
		if _, err := LoadSIP(e); err == nil || !strings.Contains(err.Error(), "HELLO_VALKEY_SENTINELS") {
			t.Errorf("sip sentinels %q: want error, got %v", v, err)
		}
		if _, err := LoadControl(e); err == nil || !strings.Contains(err.Error(), "HELLO_VALKEY_SENTINELS") {
			t.Errorf("control sentinels %q: want error, got %v", v, err)
		}
	}
	c, err := LoadSIP(env(map[string]string{"HELLO_MEMBER_HEARTBEAT": "1333ms", "HELLO_DRAIN_TIMEOUT": "1s"}))
	if err != nil || c.MemberHeartbeat != 1333*time.Millisecond || c.DrainTimeout != time.Second {
		t.Fatalf("boundary values = %s %s, %v", c.MemberHeartbeat, c.DrainTimeout, err)
	}
}

// TestLoadHATakeover fails if the takeover defaults are wrong, a disabled
// switch is read as enabled, a non-positive poll is accepted, or the jitter
// is not parsed.
func TestLoadHATakeover(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil || !c.HATakeoverEnabled || c.HATakeoverPoll != time.Second || c.HATakeoverJitter != 500*time.Millisecond {
		t.Fatalf("takeover defaults = %+v, %v", c, err)
	}
	c, err = LoadSIP(env(map[string]string{
		"HELLO_HA_TAKEOVER_ENABLED": "false", "HELLO_HA_TAKEOVER_POLL": "3s", "HELLO_HA_TAKEOVER_JITTER": "0",
	}))
	if err != nil || c.HATakeoverEnabled || c.HATakeoverPoll != 3*time.Second || c.HATakeoverJitter != 0 {
		t.Fatalf("takeover overrides = %+v, %v", c, err)
	}
}

// TestLoadMinioSmtp fails if the MinIO settings are not required together,
// if SMTP_PORT is not a port, or if SMTP_FROM is required with SMTP_HOST.
func TestLoadMinioSmtp(t *testing.T) {
	sip, err := LoadSIP(env(nil))
	if err != nil || sip.MinioEndpoint == "" || sip.MinioAccessKey == "" || sip.MinioSecretKey == "" {
		t.Fatalf("sip minio defaults missing: %+v %v", sip, err)
	}
	if _, err := LoadSIP(env(map[string]string{"MINIO_ENDPOINT": "", "MINIO_ACCESS_KEY": ""})); err == nil || !strings.Contains(err.Error(), "MINIO_ENDPOINT") {
		t.Fatalf("empty MINIO_ENDPOINT accepted: %v", err)
	}
	if _, err := LoadSIP(env(map[string]string{"MINIO_ENDPOINT": "minio:9000", "MINIO_ACCESS_KEY": "", "MINIO_SECRET_KEY": ""})); err == nil || !strings.Contains(err.Error(), "MINIO_ACCESS_KEY") {
		t.Fatalf("keys required with endpoint: %v", err)
	}
	if !sip.MinioSecure {
		t.Fatal("MINIO_SECURE should default to true (TLS); the lab sets it false explicitly")
	}
	if sip2, err := LoadSIP(env(map[string]string{"MINIO_SECURE": "false"})); err != nil || sip2.MinioSecure {
		t.Fatalf("MINIO_SECURE=false not honored: %+v %v", sip2, err)
	}
	ctl, err := LoadControl(env(nil))
	if err != nil || ctl.MinioEndpoint == "" {
		t.Fatalf("control minio: %+v %v", ctl, err)
	}
	if ctl.SmtpHost != "" {
		t.Fatalf("SMTP should default off, got %q", ctl.SmtpHost)
	}
	if _, err := LoadControl(env(map[string]string{"SMTP_HOST": "smtp", "SMTP_PORT": "notaport"})); err == nil || !strings.Contains(err.Error(), "SMTP_PORT") {
		t.Fatalf("bad SMTP_PORT accepted: %v", err)
	}
	if _, err := LoadControl(env(map[string]string{"SMTP_HOST": "smtp", "SMTP_PORT": "587"})); err == nil || !strings.Contains(err.Error(), "SMTP_FROM") {
		t.Fatalf("SMTP_FROM required with host: %v", err)
	}
	c, err := LoadControl(env(map[string]string{"SMTP_HOST": "smtp", "SMTP_PORT": "587", "SMTP_FROM": "hello@kw.watteel.lab"}))
	if err != nil || c.SmtpPort != 587 || c.SmtpFrom == "" {
		t.Fatalf("smtp config = %+v %v", c, err)
	}
}

// TestLoadMediaSettings fails if the RTP port range does not default to
// 20000-21000, parse, or reject an inverted or single-port range, if the
// force switch does not default to off, or if the recording notice switch
// does not default to on (spec interfaces).
func TestLoadMediaSettings(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.RTPPortMin != 20000 || c.RTPPortMax != 21000 {
		t.Fatalf("default RTP range = %d-%d, want 20000-21000", c.RTPPortMin, c.RTPPortMax)
	}
	if c.MediaForceAnchor {
		t.Fatal("HELLO_MEDIA_FORCE_ANCHOR should default to false")
	}
	if !c.MediaRecordingNotice {
		t.Fatal("HELLO_MEDIA_RECORDING_NOTICE should default to true")
	}
	c, err = LoadSIP(env(map[string]string{
		"HELLO_RTP_PORT_MIN": "30000", "HELLO_RTP_PORT_MAX": "30100",
		"HELLO_MEDIA_FORCE_ANCHOR": "true", "HELLO_MEDIA_RECORDING_NOTICE": "false",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.RTPPortMin != 30000 || c.RTPPortMax != 30100 || !c.MediaForceAnchor || c.MediaRecordingNotice {
		t.Fatalf("media settings = %+v", c)
	}
	for _, bad := range []map[string]string{
		{"HELLO_RTP_PORT_MIN": "40000", "HELLO_RTP_PORT_MAX": "39000"},
		{"HELLO_RTP_PORT_MIN": "50000", "HELLO_RTP_PORT_MAX": "50000"},
		{"HELLO_RTP_PORT_MIN": "0", "HELLO_RTP_PORT_MAX": "60000"},
		{"HELLO_RTP_PORT_MAX": "70000"},
		{"HELLO_RTP_PORT_MIN": "junk"},
	} {
		if _, err := LoadSIP(env(bad)); err == nil || !strings.Contains(err.Error(), "HELLO_RTP_PORT") {
			t.Fatalf("%v accepted: %v", bad, err)
		}
	}
}

// TestLoadMediaAnchorHost fails if HELLO_MEDIA_ANCHOR_HOST is not picked up,
// or accepted when it is not an IPv4 literal — the SDP answer must carry a
// routable host, and media.NewAnchor refuses anything else at runtime.
func TestLoadMediaAnchorHost(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.MediaAnchorHost != "" {
		t.Fatalf("default anchor host = %q, want empty", c.MediaAnchorHost)
	}
	c, err = LoadSIP(env(map[string]string{"HELLO_MEDIA_ANCHOR_HOST": "192.0.2.10"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.MediaAnchorHost != "192.0.2.10" {
		t.Fatalf("anchor host = %q, want 192.0.2.10", c.MediaAnchorHost)
	}
	for _, bad := range []string{"anchor.example", "fd00::1", "192.0.2.10:5060"} {
		if _, err := LoadSIP(env(map[string]string{"HELLO_MEDIA_ANCHOR_HOST": bad})); err == nil || !strings.Contains(err.Error(), "HELLO_MEDIA_ANCHOR_HOST") {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
}

// TestLoadMediaDTLSICE fails if DTLS-SRTP and ICE-lite are not on by default
// or HELLO_MEDIA_DTLS and HELLO_MEDIA_ICE do not switch them off.
func TestLoadMediaDTLSICE(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !c.MediaDTLS || !c.MediaICE {
		t.Fatalf("defaults dtls %v ice %v, want both on", c.MediaDTLS, c.MediaICE)
	}
	c, err = LoadSIP(env(map[string]string{"HELLO_MEDIA_DTLS": "false", "HELLO_MEDIA_ICE": "false"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.MediaDTLS || c.MediaICE {
		t.Fatalf("dtls %v ice %v, want both off", c.MediaDTLS, c.MediaICE)
	}
}

// TestLoadMediaWebRTC fails if WebRTC is on by default, the port default moves,
// or WebRTC is accepted without a node address, with a port inside the RTP
// range, or with a public address that is not IPv4.
func TestLoadMediaWebRTC(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.MediaWebRTCEnabled || c.MediaWebRTCPort != 21100 || c.MediaWebRTCPublicIP != "" || c.MediaWebRTCAllowCleartextHop {
		t.Fatalf("defaults: %+v", c)
	}
	if !c.VideoEnabled || c.VideoMaxKbps != 1500 || c.VideoMaxSessions != 20 {
		t.Fatalf("video defaults: %v %d %d", c.VideoEnabled, c.VideoMaxKbps, c.VideoMaxSessions)
	}
	v, err := LoadSIP(env(map[string]string{"HELLO_VIDEO_ENABLED": "false", "HELLO_VIDEO_MAX_KBPS": "800", "HELLO_VIDEO_MAX_SESSIONS": "5"}))
	if err != nil || v.VideoEnabled || v.VideoMaxKbps != 800 || v.VideoMaxSessions != 5 {
		t.Fatalf("video settings: %+v %v", v, err)
	}
	on := map[string]string{"HELLO_MEDIA_WEBRTC_ENABLED": "true", "HELLO_MEDIA_ANCHOR_HOST": "192.0.2.10", "HELLO_MEDIA_WEBRTC_PUBLIC_IP": "203.0.113.9"}
	c, err = LoadSIP(env(on))
	if err != nil {
		t.Fatal(err)
	}
	if !c.MediaWebRTCEnabled || c.MediaWebRTCPublicIP != "203.0.113.9" {
		t.Fatalf("enabled: %+v", c)
	}
	for key, bad := range map[string]map[string]string{
		"HELLO_MEDIA_WEBRTC_ENABLED":   {"HELLO_MEDIA_WEBRTC_ENABLED": "true"},
		"HELLO_MEDIA_WEBRTC_PORT":      {"HELLO_MEDIA_WEBRTC_ENABLED": "true", "HELLO_MEDIA_ANCHOR_HOST": "192.0.2.10", "HELLO_MEDIA_WEBRTC_PORT": "20500"},
		"HELLO_MEDIA_WEBRTC_PUBLIC_IP": {"HELLO_MEDIA_WEBRTC_PUBLIC_IP": "pbx.example"},
	} {
		if _, err := LoadSIP(env(bad)); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s: %v", key, err)
		}
	}
}

// TestLoadAIDefaults fails if OAuth and MCP are on without HELLO_PUBLIC_URL
// or a default lifetime or switch differs from the spec's.
func TestLoadAIDefaults(t *testing.T) {
	c, err := LoadControl(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	a := c.AI
	if a.Enabled() || a.AccessTTL != time.Hour || a.RefreshIdle != 30*24*time.Hour || a.RefreshMax != 90*24*time.Hour ||
		a.DCR || a.CIMDAllowPrivate || a.MCPAllowedOrigins != nil {
		t.Fatalf("defaults = %+v", a)
	}
}

// TestLoadAISet fails if a valid AI configuration is not read as given.
func TestLoadAISet(t *testing.T) {
	c, err := LoadControl(env(map[string]string{
		"HELLO_PUBLIC_URL": "https://hello.kw.watteel.lab/", "HELLO_OAUTH_ACCESS_TTL": "15m",
		"HELLO_OAUTH_REFRESH_TTL": "7d", "HELLO_OAUTH_REFRESH_MAX": "30d", "HELLO_OAUTH_DCR": "true",
		"HELLO_OAUTH_CIMD_ALLOW_PRIVATE": "true", "HELLO_MCP_ALLOWED_ORIGINS": "https://a.example, http://localhost:5173",
	}))
	if err != nil {
		t.Fatal(err)
	}
	a := c.AI
	if a.PublicURL != "https://hello.kw.watteel.lab" || a.AccessTTL != 15*time.Minute || a.RefreshIdle != 7*24*time.Hour ||
		a.RefreshMax != 30*24*time.Hour || !a.DCR || !a.CIMDAllowPrivate ||
		strings.Join(a.MCPAllowedOrigins, " ") != "https://a.example http://localhost:5173" {
		t.Fatalf("AI = %+v", a)
	}
	if c, err := LoadControl(env(map[string]string{"HELLO_PUBLIC_URL": "http://localhost:8081"})); err != nil || c.AI.PublicURL != "http://localhost:8081" {
		t.Fatalf("localhost public URL = %q, %v", c.AI.PublicURL, err)
	}
}

// TestLoadAIRejects fails if a public URL that is not https scheme and
// host, a non-positive or inverted lifetime, a junk switch or a junk origin
// is accepted.
func TestLoadAIRejects(t *testing.T) {
	for key, vals := range map[string][]string{
		"HELLO_PUBLIC_URL":               {"http://hello.example", "https://hello.example/app", "hello.example", "https://u:p@hello.example", "https://hello.example?x=1"},
		"HELLO_OAUTH_ACCESS_TTL":         {"0s", "-1h", "soon"},
		"HELLO_OAUTH_REFRESH_TTL":        {"0d", "91d", "x"},
		"HELLO_OAUTH_REFRESH_MAX":        {"0s", "1d"},
		"HELLO_OAUTH_DCR":                {"yes", "1"},
		"HELLO_OAUTH_CIMD_ALLOW_PRIVATE": {"on"},
		"HELLO_MCP_ALLOWED_ORIGINS":      {"https://a.example/path", "a.example", "https://a.example,,https://b.example"},
	} {
		for _, v := range vals {
			_, err := LoadControl(env(map[string]string{key: v}))
			if err == nil || !strings.Contains(err.Error(), "HELLO_") {
				t.Errorf("%s=%q accepted: %v", key, v, err)
			}
		}
	}
}

// TestLoadVoicemailVoice fails if the voicemail language and zone do not
// default to English and UTC, fall back to the provisioning zone, or accept a
// zone that does not exist.
func TestLoadVoicemailVoice(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil || c.VoicePromptLanguage != "en" || c.Timezone != "UTC" {
		t.Fatalf("defaults = %q %q %v", c.VoicePromptLanguage, c.Timezone, err)
	}
	c, err = LoadSIP(env(map[string]string{"HELLO_VOICEMAIL_LANGUAGE": "nl", "HELLO_PROV_TIMEZONE": "Europe/Brussels"}))
	if err != nil || c.VoicePromptLanguage != "nl" || c.Timezone != "Europe/Brussels" {
		t.Fatalf("provisioning zone fallback = %q %q %v", c.VoicePromptLanguage, c.Timezone, err)
	}
	c, err = LoadSIP(env(map[string]string{"HELLO_TIMEZONE": "Asia/Dubai", "HELLO_PROV_TIMEZONE": "Europe/Brussels"}))
	if err != nil || c.Timezone != "Asia/Dubai" {
		t.Fatalf("own zone = %q %v", c.Timezone, err)
	}
	if _, err := LoadSIP(env(map[string]string{"HELLO_TIMEZONE": "Mars/Olympus"})); err == nil || !strings.Contains(err.Error(), "HELLO_TIMEZONE") {
		t.Fatalf("unknown zone accepted: %v", err)
	}
	ctl, err := LoadControl(env(map[string]string{"HELLO_VOICEMAIL_LANGUAGE": "nl"}))
	if err != nil || ctl.VoicePromptLanguage != "nl" {
		t.Fatalf("control language = %q %v", ctl.VoicePromptLanguage, err)
	}
}

// TestLoadDoorCameraAllow fails if HELLO_DOOR_CAMERA_ALLOW does not default
// to nothing, read private CIDRs, or refuse loopback, link-local, public and
// malformed entries by naming the key without echoing the value.
func TestLoadDoorCameraAllow(t *testing.T) {
	c, err := LoadControl(env(nil))
	if err != nil || len(c.DoorCameraAllow) != 0 {
		t.Fatalf("default = %v, %v; want none", c.DoorCameraAllow, err)
	}
	c, err = LoadControl(env(map[string]string{"HELLO_DOOR_CAMERA_ALLOW": "192.168.10.0/24, 10.1.2.3"}))
	if err != nil || len(c.DoorCameraAllow) != 2 || c.DoorCameraAllow[0].String() != "192.168.10.0/24" || c.DoorCameraAllow[1].String() != "10.1.2.3/32" {
		t.Fatalf("two entries = %v, %v", c.DoorCameraAllow, err)
	}
	for _, bad := range []string{"127.0.0.0/8", "169.254.169.254", "8.8.8.0/24", "camera.local", "192.168.0.0/33"} {
		_, err := LoadControl(env(map[string]string{"HELLO_DOOR_CAMERA_ALLOW": bad}))
		if err == nil || !strings.Contains(err.Error(), "HELLO_DOOR_CAMERA_ALLOW") || strings.Contains(err.Error(), bad) {
			t.Errorf("%q: err = %v, want the key named and the value not echoed", bad, err)
		}
	}
}

// TestLoadDoorHangup fails if HELLO_DOOR_HANGUP_SECONDS does not default to
// 3 s, parse, or reject zero, negative and junk values.
func TestLoadDoorHangup(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil || c.DoorHangup != 3*time.Second {
		t.Fatalf("default = %v, %v; want 3s", c.DoorHangup, err)
	}
	if c, err := LoadSIP(env(map[string]string{"HELLO_DOOR_HANGUP_SECONDS": "10"})); err != nil || c.DoorHangup != 10*time.Second {
		t.Fatalf("10 = %v, %v", c.DoorHangup, err)
	}
	for _, bad := range []string{"0", "-2", "soon"} {
		if _, err := LoadSIP(env(map[string]string{"HELLO_DOOR_HANGUP_SECONDS": bad})); err == nil || !strings.Contains(err.Error(), "HELLO_DOOR_HANGUP_SECONDS") {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
}

// TestLoadFax fails if fax is on by default, if the engine address is not
// required when it is on, or if the retention is outside 1 to 3650 days.
func TestLoadFax(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Fax.Enabled || c.Fax.RetentionDays != 90 {
		t.Fatalf("defaults = %+v, want fax off and 90 days", c.Fax)
	}
	c, err = LoadSIP(env(map[string]string{"HELLO_FAX_ENABLED": "true", "HELLO_FAX_ADDR": "hello-fax:8083", "HELLO_FAX_TOKEN": "t"}))
	if err != nil || !c.Fax.Enabled || c.Fax.Addr != "hello-fax:8083" || c.Fax.Token != "t" {
		t.Fatalf("fax settings = %+v (%v)", c.Fax, err)
	}
	for name, vars := range map[string]map[string]string{
		"enabled without an address": {"HELLO_FAX_ENABLED": "true"},
		"address without a port":     {"HELLO_FAX_ENABLED": "true", "HELLO_FAX_ADDR": "hello-fax"},
		"not a boolean":              {"HELLO_FAX_ENABLED": "yes"},
		"retention too long":         {"HELLO_FAX_RETENTION_DAYS": "3651"},
		"retention zero":             {"HELLO_FAX_RETENTION_DAYS": "0"},
	} {
		if _, err := LoadSIP(env(vars)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ctl, err := LoadControl(env(map[string]string{"HELLO_FAX_RETENTION_DAYS": "3650"}))
	if err != nil || ctl.Fax.RetentionDays != 3650 {
		t.Fatalf("control fax = %+v (%v)", ctl.Fax, err)
	}
}

// TestLoadSessionTimersTrunks fails if HELLO_SIP_SESSION_TIMERS_TRUNKS is not
// off by default, does not read true, or accepts junk.
func TestLoadSessionTimersTrunks(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil || c.SessionTimersTrunks {
		t.Fatalf("default = %v, %v; want off", c.SessionTimersTrunks, err)
	}
	c, err = LoadSIP(env(map[string]string{"HELLO_SIP_SESSION_TIMERS_TRUNKS": "true"}))
	if err != nil || !c.SessionTimersTrunks {
		t.Fatalf("true = %v, %v", c.SessionTimersTrunks, err)
	}
	if _, err := LoadSIP(env(map[string]string{"HELLO_SIP_SESSION_TIMERS_TRUNKS": "yes"})); err == nil ||
		!strings.Contains(err.Error(), "HELLO_SIP_SESSION_TIMERS_TRUNKS") {
		t.Fatalf("junk accepted: %v", err)
	}
}

// TestLoadRecordingVideo fails if video recording is not on by default with
// 10 s or 4 MiB fragments and a 200 GB quota, if the settings are not read, or
// if a malformed one is accepted; hello-control reads the same quota.
func TestLoadRecordingVideo(t *testing.T) {
	c, err := LoadSIP(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !c.RecordingVideo || c.RecordingVideoSegment != 10*time.Second || c.RecordingVideoSegmentBytes != 4<<20 || c.RecordingVideoQuotaGB != 200 {
		t.Fatalf("defaults: %v %v %d %d", c.RecordingVideo, c.RecordingVideoSegment, c.RecordingVideoSegmentBytes, c.RecordingVideoQuotaGB)
	}
	v, err := LoadSIP(env(map[string]string{"HELLO_RECORDING_VIDEO": "false", "HELLO_RECORDING_VIDEO_SEGMENT": "5s",
		"HELLO_RECORDING_VIDEO_SEGMENT_BYTES": "1048576", "HELLO_RECORDING_VIDEO_QUOTA_GB": "0"}))
	if err != nil || v.RecordingVideo || v.RecordingVideoSegment != 5*time.Second || v.RecordingVideoSegmentBytes != 1<<20 || v.RecordingVideoQuotaGB != 0 {
		t.Fatalf("settings: %+v %v", v, err)
	}
	for k, bad := range map[string]string{"HELLO_RECORDING_VIDEO_SEGMENT": "100ms", "HELLO_RECORDING_VIDEO_QUOTA_GB": "-1", "HELLO_RECORDING_VIDEO_SEGMENT_BYTES": "0"} {
		if _, err := LoadSIP(env(map[string]string{k: bad})); err == nil {
			t.Errorf("%s=%s accepted", k, bad)
		}
	}
	ctl, err := LoadControl(env(map[string]string{"HELLO_RECORDING_VIDEO_QUOTA_GB": "50"}))
	if err != nil || ctl.RecordingVideoQuotaGB != 50 {
		t.Errorf("control quota = %d, %v", ctl.RecordingVideoQuotaGB, err)
	}
}
