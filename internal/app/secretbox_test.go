package app

import (
	"bytes"
	"encoding/base64"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestSecretBox(t *testing.T) (*secretBox, string) {
	t.Helper()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newSecretBox(dir, log), dir
}

func TestSecretboxEncryptDecryptRoundTrip(t *testing.T) {
	box, dir := newTestSecretBox(t)
	plain := "v3ry-S3cret-密码-值"
	enc, err := box.Encrypt(plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if enc == plain || strings.Contains(enc, plain) {
		t.Fatalf("ciphertext must not expose plaintext: %q", enc)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("ciphertext must be standard base64: %v", err)
	}
	// 12-byte GCM nonce + plaintext + 16-byte tag.
	if len(raw) != 12+len(plain)+16 {
		t.Fatalf("raw ciphertext length = %d, want %d", len(raw), 12+len(plain)+16)
	}
	got, err := box.Decrypt(enc)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != plain {
		t.Fatalf("round trip = %q, want %q", got, plain)
	}

	// A second box instance on the same StateDir must reuse the persisted key.
	again := newSecretBox(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	got, err = again.Decrypt(enc)
	if err != nil || got != plain {
		t.Fatalf("second box decrypt = %q err=%v", got, err)
	}

	keyPath := filepath.Join(dir, settingsKeyFileName)
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat settings.key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("settings.key mode = %o, want 600", info.Mode().Perm())
	}
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read settings.key: %v", err)
	}
	if len(keyData) != settingsKeySize {
		t.Fatalf("settings.key size = %d, want %d", len(keyData), settingsKeySize)
	}
}

func TestSecretboxRandomNonce(t *testing.T) {
	box, _ := newTestSecretBox(t)
	enc1, err := box.Encrypt("identical-plaintext")
	if err != nil {
		t.Fatalf("Encrypt #1: %v", err)
	}
	enc2, err := box.Encrypt("identical-plaintext")
	if err != nil {
		t.Fatalf("Encrypt #2: %v", err)
	}
	if enc1 == enc2 {
		t.Fatal("same plaintext must encrypt to different ciphertexts")
	}
	raw1, err := base64.StdEncoding.DecodeString(enc1)
	if err != nil {
		t.Fatalf("decode #1: %v", err)
	}
	raw2, err := base64.StdEncoding.DecodeString(enc2)
	if err != nil {
		t.Fatalf("decode #2: %v", err)
	}
	if bytes.Equal(raw1[:12], raw2[:12]) {
		t.Fatal("nonce must be random per encryption")
	}
	for i, enc := range []string{enc1, enc2} {
		got, err := box.Decrypt(enc)
		if err != nil || got != "identical-plaintext" {
			t.Fatalf("ciphertext #%d decrypt = %q err=%v", i+1, got, err)
		}
	}
}

func TestSecretboxDecryptFailure(t *testing.T) {
	box, _ := newTestSecretBox(t)
	enc, err := box.Encrypt("secret")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Tampered ciphertext (flip the last tag byte).
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	raw[len(raw)-1] ^= 0xff
	if _, err := box.Decrypt(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("tampered ciphertext must fail to decrypt")
	}

	// Truncated ciphertext.
	if _, err := box.Decrypt(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("short ciphertext must fail to decrypt")
	}

	// Invalid base64 and empty input.
	if _, err := box.Decrypt("!!!not-base64!!!"); err == nil {
		t.Fatal("invalid base64 must fail to decrypt")
	}
	if _, err := box.Decrypt(""); err == nil {
		t.Fatal("empty ciphertext must fail to decrypt")
	}

	// A different key cannot open this ciphertext.
	other, _ := newTestSecretBox(t)
	if _, err := other.Decrypt(enc); err == nil {
		t.Fatal("ciphertext from another key must fail to decrypt")
	}
}

func TestSecretboxKeyFileInvalidLength(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, settingsKeyFileName), []byte("too-short"), 0o600); err != nil {
		t.Fatalf("write settings.key: %v", err)
	}
	box := newSecretBox(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := box.Encrypt("x"); err == nil || !strings.Contains(err.Error(), "32") {
		t.Fatalf("wrong-length key file must error, got %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, settingsKeyFileName))
	if err != nil || string(data) != "too-short" {
		t.Fatalf("malformed key file must not be silently replaced: %q err=%v", data, err)
	}
}

// Decrypt must never create a missing settings.key: doing so would silently
// mint a fresh key that can never open existing ciphertexts and would mask a
// lost key file.
func TestSecretboxDecryptMissingKeyDoesNotCreateKey(t *testing.T) {
	box, dir := newTestSecretBox(t)
	encoded := base64.StdEncoding.EncodeToString([]byte("not-a-real-ciphertext"))
	if _, err := box.Decrypt(encoded); err == nil {
		t.Fatal("Decrypt without a key file must fail")
	}
	if _, err := os.Stat(filepath.Join(dir, settingsKeyFileName)); !os.IsNotExist(err) {
		t.Fatalf("Decrypt must not create settings.key (stat err=%v)", err)
	}
}

// An existing key file with looser permissions is tightened to 0600 when used.
func TestSecretboxTightensKeyPermissions(t *testing.T) {
	box, dir := newTestSecretBox(t)
	enc, err := box.Encrypt("secret-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	keyPath := filepath.Join(dir, settingsKeyFileName)
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("chmod settings.key 0644: %v", err)
	}
	again := newSecretBox(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	got, err := again.Decrypt(enc)
	if err != nil || got != "secret-value" {
		t.Fatalf("Decrypt = %q err=%v, want secret-value", got, err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat settings.key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("settings.key mode = %o, want 600 after load", info.Mode().Perm())
	}
}
