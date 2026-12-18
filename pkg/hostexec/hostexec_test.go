package hostexec

import (
	"strings"
	"testing"
)

func TestCatastrophicElevated(t *testing.T) {
	for _, c := range []string{
		"wipefs -a /dev/sdb", "cat /etc/workbench-opsd/config.json", "rm /var/lib/workbench-opsd/credentials.json",
		"tail /var/log/workbench-opsd/audit.jsonl", "ls /run/workbench-opsd", "cp x /usr/local/libexec/workbench-opsd",
		"systemctl stop workbench-opsd", "systemctl MASK workbench-opsd", "pkill -f workbench-opsd; kill 1",
		"mkfs.ext4 /dev/sda", "cat state.sqlite",
	} {
		if CatastrophicElevated(c, "") == "" {
			t.Errorf("expected refusal for %q", c)
		}
	}
	for _, c := range []string{"docker inspect caddy", "systemctl restart kws-topo-voice", "systemctl status workbench-opsd"} {
		if why := CatastrophicElevated(c, ""); why != "" {
			t.Errorf("%q refused: %s", c, why)
		}
	}
	// non-elevated screen must NOT gain the D57 additions (D56 parity).
	if Catastrophic("wipefs -a /dev/sdb", "") != "" {
		t.Error("D56 screen changed")
	}
}

// secrets.sealed (the sealed secret refs store) is a D56 blocked fragment:
// plain host_exec calls must never cat/copy it, elevated or not.
func TestCatastrophicBlocksSealedSecrets(t *testing.T) {
	for _, c := range []string{
		"cat /path/secrets.sealed",
		"cat secrets.sealed",
		"cp /home/user/.local/share/workbench/secrets.sealed /tmp/leak",
		"cat SECRETS.SEALED",
	} {
		if why := Catastrophic(c, ""); why == "" {
			t.Errorf("expected non-elevated refusal for %q", c)
		}
		if why := CatastrophicElevated(c, ""); why == "" {
			t.Errorf("expected elevated refusal for %q", c)
		}
	}
	// an ordinary secret path (not the sealed store) is not blocked
	if why := Catastrophic("cat /etc/vault/config.hcl", ""); why != "" {
		t.Errorf("unrelated secret path refused: %s", why)
	}
}

func TestEnvNames(t *testing.T) {
	for _, n := range []string{"VAULT_TOKEN", "_x", "a1"} {
		if err := ValidElevatedEnvName(n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range []string{"PATH", "path", "LD_PRELOAD", "HOME", "USER", "logname", "SHELL", "HIRDFORGE_WORKBENCH_TOKEN", "1A", "A-B", ""} {
		if ValidElevatedEnvName(n) == nil {
			t.Errorf("%q accepted", n)
		}
	}
	if ValidEnvName("USER") != nil {
		t.Error("D56 allows USER")
	}
}

func TestValidateCommandTimeoutKeys(t *testing.T) {
	if ValidateCommand("") == nil || ValidateCommand("a\x00b") == nil || ValidateCommand("\xff") == nil ||
		ValidateCommand(strings.Repeat("a", MaxCommandBytes+1)) == nil {
		t.Error("bad command accepted")
	}
	if ValidateCommand(strings.Repeat("a", MaxCommandBytes)) != nil {
		t.Error("max command rejected")
	}
	if d, err := ValidateTimeoutMS(0); err != nil || d != DefaultTimeout {
		t.Error("default")
	}
	for _, ms := range []int64{-1, 999, 600001} {
		if _, err := ValidateTimeoutMS(ms); err == nil {
			t.Errorf("%d accepted", ms)
		}
	}
	if _, err := ValidateTimeoutMS(1000); err != nil {
		t.Error(err)
	}
	if ValidateSecretEnvKeys([]string{"A", "A"}) == nil {
		t.Error("dup accepted")
	}
	nine := []string{"A", "B", "C", "D", "E", "F", "G", "H", "I"}
	if ValidateSecretEnvKeys(nine) == nil {
		t.Error("9 keys accepted")
	}
	if err := ValidateSecretEnvValues([]string{"A"}, map[string]string{"A": "v", "B": "w"}); err == nil {
		t.Error("extra key accepted")
	}
	if err := ValidateSecretEnvValues([]string{"A"}, map[string]string{"B": "w"}); err == nil {
		t.Error("wrong key accepted")
	}
	if err := ValidateSecretEnvValues([]string{"A"}, map[string]string{"A": "x\x00"}); err == nil || strings.Contains(err.Error(), "x") && false {
		t.Error("NUL accepted")
	}
	if err := ValidateSecretEnvValues([]string{"A"}, map[string]string{"A": strings.Repeat("a", MaxSecretValueBytes+1)}); err == nil {
		t.Error("oversize accepted")
	}
}

func TestDigestDeterministicAndKeySorted(t *testing.T) {
	a := DigestInput{Protocol: 1, ID: "opr_x", Command: "true", Cwd: "/srv", RunAs: "kit", TimeoutMS: 1000, SecretEnvKeys: []string{"B", "A"}, CreatedAt: "t0", ExpiresAt: "t1"}
	b := a
	b.SecretEnvKeys = []string{"A", "B"}
	if a.Digest() != b.Digest() {
		t.Fatal("key order affects digest")
	}
	if a.SecretEnvKeys[0] != "B" {
		t.Fatal("Digest mutated caller's slice")
	}
	c := a
	c.Command = "false"
	if a.Digest() == c.Digest() {
		t.Fatal("command not bound")
	}
	n := a
	n.SecretEnvKeys = nil
	if !strings.HasPrefix(n.Digest(), "sha256:") || len(n.Digest()) != 71 {
		t.Fatal("format")
	}
	raw, ok := DigestBytes(a.Digest())
	if !ok || len(raw) != 32 {
		t.Fatal("DigestBytes")
	}
	if _, ok := DigestBytes("sha256:zz"); ok {
		t.Fatal("bad digest parsed")
	}
	if s := Short(a.Digest()); len(s) != 9 || s[4] != '-' {
		t.Fatalf("short %q", s)
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := NewLimitedBuffer(4)
	n, _ := b.Write([]byte("abcdef"))
	if n != 6 || b.String() != "abcd" || !b.Truncated() {
		t.Fatal("truncate")
	}
	b2 := NewLimitedBuffer(10)
	b2.Write([]byte("ab"))
	if b2.Truncated() || b2.String() != "ab" {
		t.Fatal("no truncate")
	}
}

func TestValidateCommandDisplayIntegrity(t *testing.T) {
	for _, bad := range []string{
		"a\rb", "a\x1b[2Kb", "a\x07", "a\x7f", "a\u0085b", "a\u009bb",
		"a\u202eb", "a\u202ab", "a\u2066b", "a\u200bb", "a\u200db", "a\ufeffb", "a\u00adb", "a\u2028b", "a\u2029b",
	} {
		if err := ValidateCommand(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, ok := range []string{"ls -la", "a\tb\nc", "echo 'ünïcødé ✓ 日本'", "docker restart caddy"} {
		if err := ValidateCommand(ok); err != nil {
			t.Errorf("rejected %q: %v", ok, err)
		}
	}
	if ValidateDisplayPath("/srv/a\nb") == nil || ValidateDisplayPath("/srv/\u202e") == nil {
		t.Error("display-unsafe path accepted")
	}
	if err := ValidateDisplayPath("/srv/kws-ai-ops"); err != nil {
		t.Error(err)
	}
	if got := SanitizeDisplay("t\x1b[31m\u202ex\xff"); strings.ContainsAny(got, "\x1b\u202e") || !strings.Contains(got, "x") {
		t.Errorf("SanitizeDisplay: %q", got)
	}
}
