package app

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

const (
	// settingsKeyFileName is the AES-256 key file stored next to settings.json
	// inside StateDir, so a backup or Docker volume carries both key and data.
	settingsKeyFileName = "settings.key"
	// settingsKeySize is the raw AES-256 key length in bytes.
	settingsKeySize = 32
)

// secretBox encrypts credential values at rest with AES-256-GCM. The key lives
// in StateDir/settings.key (32 random bytes, 0600, atomic write) and is lazily
// created on first use. Ciphertext format is base64(nonce || ciphertext+tag);
// a fresh random nonce per value keeps equal plaintexts unlinkable.
type secretBox struct {
	mu  sync.Mutex
	dir string
	log *slog.Logger
	key []byte
}

func newSecretBox(dir string, log *slog.Logger) *secretBox {
	if log == nil {
		log = slog.Default()
	}
	return &secretBox{dir: dir, log: log}
}

func (b *secretBox) keyPath() string {
	return filepath.Join(b.dir, settingsKeyFileName)
}

// loadKey returns the cached AES key. With create=true a missing key file is
// generated (0600, atomic) — only Encrypt may create one, because reading or
// decrypting must never mint a new key that would orphan existing ciphertexts.
// An existing key file of the wrong length is an error and is never replaced
// silently: overwriting it would destroy every stored credential. An existing
// key with looser permissions is tightened to 0600 before use.
func (b *secretBox) loadKey(create bool) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.key) == settingsKeySize {
		return b.key, nil
	}
	data, err := os.ReadFile(b.keyPath())
	if err == nil {
		if len(data) != settingsKeySize {
			return nil, fmt.Errorf("密钥文件 %s 长度为 %d 字节，应为 %d 字节", b.keyPath(), len(data), settingsKeySize)
		}
		if info, statErr := os.Stat(b.keyPath()); statErr != nil {
			return nil, fmt.Errorf("读取密钥文件 %s 权限失败：%w", b.keyPath(), statErr)
		} else if info.Mode().Perm() != 0o600 {
			if chmodErr := os.Chmod(b.keyPath(), 0o600); chmodErr != nil {
				return nil, fmt.Errorf("收紧密钥文件 %s 权限失败：%w", b.keyPath(), chmodErr)
			}
		}
		b.key = data
		return b.key, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取密钥文件 %s 失败：%w", b.keyPath(), err)
	}
	if !create {
		return nil, fmt.Errorf("密钥文件 %s 不存在，无法解密已存储的凭据", b.keyPath())
	}
	key, err := newSettingsKey()
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(b.keyPath(), key); err != nil {
		return nil, fmt.Errorf("写入密钥文件 %s 失败：%w", b.keyPath(), err)
	}
	b.key = key
	b.log.Info("已生成设置加密密钥", "path", b.keyPath())
	return b.key, nil
}

// newSettingsKey returns 32 bytes from crypto/rand.
func newSettingsKey() ([]byte, error) {
	key := make([]byte, settingsKeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("生成密钥随机数失败：%w", err)
	}
	return key, nil
}

// Encrypt seals plaintext with AES-256-GCM and returns base64(nonce || ct+tag).
func (b *secretBox) Encrypt(plaintext string) (string, error) {
	key, err := b.loadKey(true)
	if err != nil {
		return "", err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("生成加密随机数失败：%w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt opens one base64(nonce || ct+tag) value. Any corrupt input or wrong
// key returns an error; callers treat that as "no credential" plus a warning.
func (b *secretBox) Decrypt(encoded string) (string, error) {
	if encoded == "" {
		return "", errors.New("密文为空")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("密文 base64 解码失败：%w", err)
	}
	key, err := b.loadKey(false)
	if err != nil {
		return "", err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize+gcm.Overhead() {
		return "", errors.New("密文长度不足")
	}
	nonce, ciphertext := raw[:nonceSize], raw[nonceSize:]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("密文解密失败：%w", err)
	}
	return string(plain), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("初始化加密算法失败：%w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化 GCM 失败：%w", err)
	}
	return gcm, nil
}
