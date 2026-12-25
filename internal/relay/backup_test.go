package relay

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPass = "correct horse battery"

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestBackupEncryptedRoundTrip(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	original := readFile(t, path)
	b, err := BackupConfig(path, testPass)
	require.NoError(t, err)
	assert.True(t, b.Encrypted)
	assert.True(t, BackupEncrypted([]byte(b.Content)))
	assert.NotContains(t, b.Content, "0123456789abcdef-secret")

	// On a new machine: byte for byte, nothing to keep.
	fresh := filepath.Join(t.TempDir(), "config.yaml")
	prev, err := RestoreConfig(fresh, []byte(b.Content), testPass)
	require.NoError(t, err)
	assert.Empty(t, prev)
	assert.Equal(t, original, readFile(t, fresh))
	fi, err := os.Stat(fresh)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	// Over another config, even a broken one, which is kept.
	require.NoError(t, os.WriteFile(path, []byte("garmin: ["), 0o600))
	prev, err = RestoreConfig(path, []byte(b.Content), testPass)
	require.NoError(t, err)
	assert.Equal(t, path+".bak", prev)
	assert.Equal(t, "garmin: [", readFile(t, prev))
	assert.Equal(t, original, readFile(t, path))
}

func TestBackupWithoutSecrets(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	s := readFile(t, path) + "\n# old password: hunter2hunter2\n"
	s = strings.Replace(s, "openwa:\n", "openwa:\n  headers: [{name: X-Token, value: header-token}]\n", 1)
	require.NoError(t, os.WriteFile(path, []byte(s), 0o600))
	b, err := BackupConfig(path, "")
	require.NoError(t, err)
	for _, secret := range []string{"0123456789abcdef-secret", "replace-with-your-openwa-api-key", "header-token", "hunter2"} {
		assert.NotContains(t, b.Content, secret)
	}

	// The secrets in place are kept, the rest comes from the backup.
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(s, "+4712345678", "+4799999999", 1)), 0o600))
	_, err = RestoreConfig(path, []byte(b.Content), "")
	require.NoError(t, err)
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "+4712345678", cfg.Garmin.Phone)
	assert.Equal(t, "0123456789abcdef-secret", cfg.OpenWA.Webhook.Secret)
	assert.Equal(t, "header-token", cfg.OpenWA.Headers[0].Value)

	_, err = RestoreConfig(filepath.Join(t.TempDir(), "config.yaml"), []byte(b.Content), "")
	assert.ErrorContains(t, err, "has no secrets")
}

func TestRestoreRefusesBadBackups(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	before := readFile(t, path)
	b, err := BackupConfig(path, testPass)
	require.NoError(t, err)
	edit := func(f func(*backupEnvelope)) string {
		var env backupEnvelope
		require.NoError(t, json.Unmarshal([]byte(b.Content), &env))
		f(&env)
		out, err := json.Marshal(env)
		require.NoError(t, err)
		return string(out)
	}
	for name, tc := range map[string]struct{ content, pass, want string }{
		"no passphrase":    {b.Content, "", "enter its passphrase"},
		"wrong passphrase": {b.Content, "wrong passphrase", "wrong passphrase"},
		"tampered":         {edit(func(e *backupEnvelope) { e.Data[0] ^= 1 }), testPass, "wrong passphrase"},
		"huge iterations":  {edit(func(e *backupEnvelope) { e.Iterations = 1 << 40 }), testPass, "damaged"},
		"bad nonce":        {edit(func(e *backupEnvelope) { e.Nonce = nil }), testPass, "damaged"},
		"newer format":     {edit(func(e *backupEnvelope) { e.Version = 2 }), testPass, "newer version"},
		"empty":            {"", "", "not a config backup"},
		"not a mapping":    {"hello", "", "not a config backup"},
		"not yaml":         {"a: [", "", "not a config backup"},
		"another file":     {`{"foo": 1}`, "", "garmin.phone is required"},
	} {
		_, err := RestoreConfig(path, []byte(tc.content), tc.pass)
		assert.ErrorContains(t, err, tc.want, name)
	}
	assert.Equal(t, before, readFile(t, path))
	assert.NoFileExists(t, path+".bak")

	_, err = BackupConfig(path, "short")
	assert.ErrorContains(t, err, "at least 8")
}

func TestAdminBackupRestore(t *testing.T) {
	path := writeExampleConfig(t, "http://openwa:2785")
	original := readFile(t, path)
	a := NewAdmin(path, AdminConfig{}, "test", nil, discardLog())
	c := adminClient{t: t, h: a.Handler()}

	rec := c.do(http.MethodPost, "/api/config/backup", map[string]string{"passphrase": testPass})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var b Backup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b))

	changed := strings.Replace(original, "+4712345678", "+4799999999", 1)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o600))
	rec = c.do(http.MethodPost, "/api/config/restore", map[string]string{"content": b.Content, "passphrase": "nope"})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Equal(t, changed, readFile(t, path))

	rec = c.do(http.MethodPost, "/api/config/restore", map[string]string{"content": b.Content, "passphrase": testPass})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"restart_needed":true`)
	assert.Equal(t, original, readFile(t, path))
	assert.False(t, a.savedAt.IsZero())
	require.NotNil(t, a.oldHook, "the replaced webhook registration is cleaned up later")
}
