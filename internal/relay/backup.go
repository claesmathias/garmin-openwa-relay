package relay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// A config backup is one of two files:
//
//   - with a passphrase: a JSON envelope holding the whole config file as
//     written, secrets and comments included, encrypted with AES-256-GCM;
//   - without: a readable config.yaml with every secret blank. Restoring it
//     keeps the secrets that are in place, as saving the Config tab does.
//
// Garmin logins are not in it: their tokens are replaced while the relay runs,
// so an old copy is soon worthless. Log in again after moving to a new machine.

const (
	backupFormat = "garmin-openwa-relay-backup"
	// backupIterations is OWASP's figure for PBKDF2-HMAC-SHA256.
	backupIterations    = 600_000
	maxBackupIterations = 10_000_000 // so a crafted file cannot hang the relay
	minPassphrase       = 8
	// maxBackupSize bounds the config in a backup. Encrypted and wrapped in
	// JSON it stays within what readJSON accepts.
	maxBackupSize = 512 << 10
)

type backupEnvelope struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	CreatedAt  string `json:"created_at,omitempty"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       []byte `json:"salt"`
	Nonce      []byte `json:"nonce"`
	Data       []byte `json:"data"`
}

// Backup is a config backup ready to be stored.
type Backup struct {
	Filename string `json:"filename"`
	Content  string `json:"content"`
	// Encrypted backups hold the secrets; others have them blanked.
	Encrypted bool `json:"encrypted"`
}

// BackupConfig makes a backup of the config file at path, encrypted and with
// its secrets when passphrase is set, readable and without them when not.
func BackupConfig(path, passphrase string) (*Backup, error) {
	now := time.Now()
	name := "garmin-openwa-relay-backup-" + now.Format("20060102-150405")
	if passphrase == "" {
		cfg, err := loadRawConfig(path)
		if err != nil {
			return nil, err
		}
		blankSecrets(&cfg)
		// Written from the settings, not copied from the file: a comment there
		// may hold an old key.
		var buf bytes.Buffer
		fmt.Fprintf(&buf, "# garmin-openwa-relay config backup, %s.\n"+
			"# Secrets are left out. Restoring this file keeps the ones in place.\n\n", now.Format(time.RFC3339))
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(cfg); err != nil {
			return nil, err
		}
		return &Backup{Filename: name + ".yaml", Content: buf.String()}, nil
	}
	if len(passphrase) < minPassphrase {
		return nil, fmt.Errorf("the passphrase must be at least %d characters", minPassphrase)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > maxBackupSize {
		return nil, fmt.Errorf("%s is too large to back up", path)
	}
	env := backupEnvelope{
		Format: backupFormat, Version: 1, CreatedAt: now.Format(time.RFC3339),
		KDF: "pbkdf2-sha256", Iterations: backupIterations, Salt: make([]byte, 16),
	}
	_, _ = rand.Read(env.Salt) // never fails
	gcm, err := backupCipher(passphrase, env)
	if err != nil {
		return nil, err
	}
	env.Nonce = make([]byte, gcm.NonceSize())
	_, _ = rand.Read(env.Nonce)
	env.Data = gcm.Seal(nil, env.Nonce, data, []byte(backupFormat))
	out, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, err
	}
	return &Backup{Filename: name + ".json", Content: string(out) + "\n", Encrypted: true}, nil
}

func backupCipher(passphrase string, env backupEnvelope) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, passphrase, env.Salt, env.Iterations, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func parseEnvelope(data []byte) (env backupEnvelope, ok bool) {
	err := json.Unmarshal(data, &env)
	return env, err == nil && env.Format == backupFormat
}

// BackupEncrypted reports whether data is a backup that needs a passphrase.
func BackupEncrypted(data []byte) bool {
	_, ok := parseEnvelope(data)
	return ok
}

// openBackup returns the config file in a backup, and whether the backup was
// an encrypted one. Anything that is not an envelope is taken as a config
// file, so a plain copy of config.yaml restores too.
func openBackup(data []byte, passphrase string) (config []byte, encrypted bool, err error) {
	env, ok := parseEnvelope(data)
	if !ok {
		return data, false, nil
	}
	if env.Version != 1 || env.KDF != "pbkdf2-sha256" {
		return nil, true, fmt.Errorf("this backup was made by a newer version of the relay (format %d)", env.Version)
	}
	if env.Iterations < 1 || env.Iterations > maxBackupIterations || len(env.Salt) == 0 || len(env.Nonce) != 12 {
		return nil, true, errors.New("the backup file is damaged")
	}
	if passphrase == "" {
		return nil, true, errors.New("this backup is encrypted: enter its passphrase")
	}
	gcm, err := backupCipher(passphrase, env)
	if err != nil {
		return nil, true, err
	}
	config, err = gcm.Open(nil, env.Nonce, env.Data, []byte(backupFormat))
	if err != nil {
		return nil, true, errors.New("wrong passphrase, or the backup file is damaged")
	}
	return config, true, nil
}

// RestoreConfig replaces the config file at path with the one in a backup,
// after checking that the relay can run with it. It keeps the file it replaces
// as <path>.bak, whose name it returns ("" when there was none).
func RestoreConfig(path string, data []byte, passphrase string) (previous string, err error) {
	content, encrypted, err := openBackup(data, passphrase)
	if err != nil {
		return "", err
	}
	// Unknown keys are ignored, as Load does.
	var root yaml.Node
	if err := yaml.Unmarshal(content, &root); err != nil {
		return "", fmt.Errorf("not a config backup: %w", err)
	}
	if root.Kind != yaml.DocumentNode || root.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("not a config backup")
	}
	next := DefaultConfig()
	if err := root.Decode(&next); err != nil {
		return "", fmt.Errorf("not a config backup: %w", err)
	}

	// An encrypted backup is complete: a secret blank in it was not set. In a
	// readable one it may have been left out.
	filled := false
	if !encrypted {
		if current, err := loadRawConfig(path); err == nil {
			filled = fillSecrets(&next, &current)
		}
	}
	check, err := roundTrip(next)
	if err != nil {
		return "", err
	}
	check.normalize()
	if err := check.Validate(); err != nil {
		if !encrypted {
			return "", fmt.Errorf("the config in this backup cannot be used: %w (a backup without a passphrase has no secrets, and needs a config with them in place)", err)
		}
		return "", fmt.Errorf("the config in this backup cannot be used: %w", err)
	}

	old, err := os.ReadFile(path)
	switch {
	case err == nil:
		previous = path + ".bak"
		if err := writeFileAtomic(previous, old, 0o600); err != nil {
			return "", fmt.Errorf("keeping the current config as %s: %w", previous, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	if filled {
		return previous, writeConfigPreserving(path, next)
	}
	return previous, writeFileAtomic(path, content, 0o600)
}

// blankSecrets removes the secrets and header values (which often carry
// tokens) from cfg, and reports which secrets were set.
func blankSecrets(cfg *Config) map[string]bool {
	set := map[string]bool{}
	for _, f := range secretFields {
		p := f.ptr(cfg)
		set[f.name] = *p != ""
		*p = ""
	}
	for _, hs := range [][]Header{cfg.OpenWA.Headers, cfg.OpenWA.Webhook.Headers, cfg.Alerts.Webhook.Headers} {
		for i := range hs {
			hs[i].Value = ""
		}
	}
	return set
}

// fillSecrets gives secrets and header values left blank in next the ones of
// current, and reports whether it filled any.
func fillSecrets(next, current *Config) bool {
	filled := false
	for _, f := range secretFields {
		if p, cur := f.ptr(next), *f.ptr(current); *p == "" && cur != "" {
			*p, filled = cur, true
		}
	}
	for _, hs := range [][2][]Header{
		{next.OpenWA.Headers, current.OpenWA.Headers},
		{next.OpenWA.Webhook.Headers, current.OpenWA.Webhook.Headers},
		{next.Alerts.Webhook.Headers, current.Alerts.Webhook.Headers},
	} {
		filled = keepHeaderValues(hs[0], hs[1]) || filled
	}
	return filled
}

// keepHeaderValues fills header values left blank with the stored value of
// the header of the same name, the way blank secrets keep theirs.
func keepHeaderValues(next, current []Header) bool {
	stored := map[string]string{}
	for _, h := range current {
		stored[http.CanonicalHeaderKey(strings.TrimSpace(h.Name))] = h.Value
	}
	filled := false
	for i, h := range next {
		if v := stored[http.CanonicalHeaderKey(strings.TrimSpace(h.Name))]; strings.TrimSpace(h.Value) == "" && v != "" {
			next[i].Value, filled = v, true
		}
	}
	return filled
}

func (a *Admin) handleBackup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Passphrase string `json:"passphrase"`
	}
	if err := readJSON(r, w, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: %v", err)
		return
	}
	b, err := BackupConfig(a.path, body.Passphrase)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "%v", err)
		return
	}
	a.log.Info("Config backup downloaded from the admin page", "with_secrets", b.Encrypted)
	writeJSON(w, http.StatusOK, b)
}

func (a *Admin) handleRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Content    string `json:"content"`
		Passphrase string `json:"passphrase"`
	}
	if err := readJSON(r, w, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: %v", err)
		return
	}
	before, _ := Load(a.path)
	previous, err := RestoreConfig(a.path, []byte(body.Content), body.Passphrase)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	a.log.Info("Config restored from a backup on the admin page", "path", a.path, "previous", previous)
	resp := a.configSaved(before)
	resp["previous"] = previous
	writeJSON(w, http.StatusOK, resp)
}
