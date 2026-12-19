package install

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"filippo.io/age"

	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
)

// BackupKeyVar is the install's backup key: the secret its backups' seals are made under. A
// release that runs backups generates it as any secret, and `secrets export` carries it, so a
// machine made again from the export proves the backups of the one it replaces. It is no service's:
// no compose file reads it, and no answer of the app socket holds it.
const BackupKeyVar = "STOWAGE_BACKUP_KEY"

// backupSecret is the secret a release that runs backups has for them; none on Kubernetes, where
// no install runs one.
func (in *Installer) backupSecret() []spec.Secret {
	if in.kube || !providers.RunsBackups(in.R.Spec) {
		return nil
	}
	return []spec.Secret{{Key: BackupKeyVar, Gen: "hex32"}}
}

// minBackupKey is the shortest key a seal is made or believed under, in bytes: a missing one (an
// empty value) would let anyone make a seal.
const minBackupKey = 32

// backupKey is the install's backup key, nil when env holds none.
func backupKey(env *EnvFile) []byte {
	v, _ := env.Get(BackupKeyVar)
	if len(v) < minBackupKey {
		return nil
	}
	return []byte(v)
}

// sealSuffix ends the name of a backup's seal.
const sealSuffix = ".seal.age"

// sealObject names the seal beside the backup obj.
func sealObject(obj string) string {
	base, _ := backupBase(obj)
	return base + sealSuffix
}

// sealMAC is the algorithm seals are made with; sealContext what is authenticated before a seal's
// payload, so nothing else made under the key passes for one.
const (
	sealMAC     = "hmac-sha384"
	sealContext = "stowage backup seal\n"
)

// backupSeal is the object proving a backup wherever it is stored: Payload is a sealedBackup's
// JSON, MAC its authentication under the install's backup key. It is stored encrypted as every
// object of a backup is.
type backupSeal struct {
	Algorithm string `json:"algorithm"`
	Payload   []byte `json:"payload"`
	MAC       []byte `json:"mac"`
}

// sealedBackup is every object of one backup, its name to the SHA-256 (hex) of what it holds once
// decrypted: a tool that encrypts a backup again for other keys keeps it proven. The names say the
// rest: the project, the profile, when it was taken and from which release.
type sealedBackup struct {
	Objects map[string]string `json:"objects"`
}

func macOf(key, payload []byte) []byte {
	m := hmac.New(sha512.New384, key)
	m.Write([]byte(sealContext))
	m.Write(payload)
	return m.Sum(nil)
}

// sealBackup is the seal of the backup whose objects are sums, made under key.
func sealBackup(key []byte, sums map[string]string) ([]byte, error) {
	payload, err := json.Marshal(sealedBackup{Objects: sums})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(backupSeal{Algorithm: sealMAC, Payload: payload, MAC: macOf(key, payload)})
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// openSeal is the objects raw seals under key; false when it is no seal made under it.
func openSeal(key, raw []byte) (map[string]string, bool) {
	if len(key) < minBackupKey {
		return nil, false
	}
	var s backupSeal
	if !decodeWhole(raw, &s) || s.Algorithm != sealMAC || !hmac.Equal(s.MAC, macOf(key, s.Payload)) {
		return nil, false
	}
	var b sealedBackup
	if !decodeWhole(s.Payload, &b) || len(b.Objects) == 0 {
		return nil, false
	}
	return b.Objects, true
}

// decodeWhole strictly decodes raw, one JSON value and nothing after it, into v.
func decodeWhole(raw []byte, v any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && trailingSpace(dec)
}

// maxSeal bounds a seal read.
const maxSeal = 1 << 20

// readSeal is the objects the seal of the backup obj in st, decrypted by ids, proves under key, or
// why it proves none. Unless unrecorded, a seal that could not be read
// and an identity that does not open it are errors.
func (h *Hostd) readSeal(ctx context.Context, st backupStore, stage, obj string, key []byte, ids []age.Identity, unrecorded bool) (map[string]string, string, error) {
	if key == nil {
		return nil, "this install has no backup key to read a seal with", nil
	}
	name := sealObject(obj)
	// unread is a seal the store does not give: another try may, so it is a failure, unless the
	// operator goes on without it.
	unread := func(err error) (map[string]string, string, error) {
		if unrecorded {
			return nil, fmt.Sprintf("its seal (%s) does not read (%v)", st.shown(name), err), nil
		}
		return nil, "", fmt.Errorf("the backup's seal, %s, does not read: %w (restore again once it does; with restore --unrecorded, the backup loads unchecked: only for a backup you made)", st.shown(name), err)
	}
	size, err := st.size(ctx, name)
	switch {
	case errors.Is(err, errObjectAbsent):
		return nil, "the backup has no seal (" + st.shown(name) + ")", nil
	case err != nil:
		return unread(err)
	}
	foreign := "its seal (" + st.shown(name) + ") was not made under this install's backup key: another install took it, or the seal was changed"
	if size > maxSeal {
		return nil, foreign, nil
	}
	f, _, done, err := st.fetch(ctx, stage, name)
	if err != nil {
		return unread(err)
	}
	defer done()
	plain, err := age.Decrypt(f, ids...)
	if errors.As(err, new(*age.NoIdentityMatchError)) && !unrecorded {
		// Most likely a wrong identity, which opens none of the backup's objects: --unrecorded,
		// what a seal proving nothing calls for, would not help.
		return nil, "", fmt.Errorf("decrypting the backup's seal, %s: %w (is the identity one of the backup's recipients?)", st.shown(name), err)
	}
	if err != nil {
		return nil, fmt.Sprintf("its seal (%s) does not open (%v)", st.shown(name), err), nil
	}
	raw, err := io.ReadAll(io.LimitReader(plain, maxSeal+1))
	if err != nil {
		return nil, fmt.Sprintf("its seal (%s) does not decrypt whole (%v)", st.shown(name), err), nil
	}
	objects, ok := openSeal(key, raw)
	if !ok {
		return nil, foreign, nil
	}
	return objects, "", nil
}
