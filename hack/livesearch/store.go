package main

import (
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/minio/highwayhash"
	"golang.org/x/crypto/chacha20poly1305"
)

// singleReplica sets the replica count of each stream in the copy to 1, and
// answers the names of the streams. A server that is alone does not open a stream
// with more replicas. The files keep the format of the NATS server: the sealed
// settings, the sealed key of the stream, and a sum of the settings.
func singleReplica(dir, key string) ([]string, error) {
	metas, err := filepath.Glob(filepath.Join(dir, "jetstream", "*", "streams", "*", "meta.inf"))
	if err != nil || len(metas) == 0 {
		return nil, errors.New("the copy of the bus holds no stream")
	}
	names := make([]string, len(metas))
	for i, meta := range metas {
		stream := filepath.Dir(meta)
		names[i] = filepath.Base(stream)
		account := filepath.Base(filepath.Dir(filepath.Dir(stream)))
		if err := setSingleReplica(stream, key, account, names[i]); err != nil {
			return nil, fmt.Errorf("the stream %s of the copy: %w", names[i], err)
		}
	}
	return names, nil
}

func setSingleReplica(dir, key, account, name string) error {
	sealed, err := os.ReadFile(filepath.Join(dir, "meta.inf"))
	if err != nil {
		return err
	}
	sealedKey, err := os.ReadFile(filepath.Join(dir, "meta.key"))
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(account + name))
	outer, err := chacha20poly1305.NewX(mac.Sum(nil))
	if err != nil {
		return err
	}
	streamKey, err := unseal(outer, sealedKey)
	if err != nil {
		return err
	}
	inner, err := chacha20poly1305.NewX(streamKey)
	if err != nil {
		return err
	}
	plain, err := unseal(inner, sealed)
	if err != nil {
		return err
	}
	// Raw fields keep each setting that this program does not know.
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(plain, &settings); err != nil {
		return errors.New("the settings are not JSON")
	}
	settings["num_replicas"] = json.RawMessage("1")
	if plain, err = json.Marshal(settings); err != nil {
		return err
	}
	nonce := make([]byte, inner.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed = inner.Seal(nonce, nonce, plain, nil)
	sumKey := sha256.Sum256([]byte(name))
	sum, err := highwayhash.New64(sumKey[:])
	if err != nil {
		return err
	}
	_, _ = sum.Write(sealed)
	return errors.Join(
		os.WriteFile(filepath.Join(dir, "meta.inf"), sealed, 0o600),
		os.WriteFile(filepath.Join(dir, "meta.sum"), []byte(hex.EncodeToString(sum.Sum(nil))), 0o600))
}

func unseal(c cipher.AEAD, data []byte) ([]byte, error) {
	if len(data) < c.NonceSize() {
		return nil, errors.New("a sealed file is too short")
	}
	out, err := c.Open(nil, data[:c.NonceSize()], data[c.NonceSize():], nil)
	if err != nil {
		return nil, errors.New("the key does not open the store")
	}
	return out, nil
}
