package install

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/norvexlabs/stowage/internal/kairos"
)

// cloudConfigHeader is the line a cloud-config begins with, which the installer ISO's
// /config.yaml holds as published (kairos.ISOConfig).
const cloudConfigHeader = "#cloud-config\n"

// writeISOSeed writes the cloud-config userData over the installer ISO at path's /config.yaml, in
// place, padded with comment lines to the file's size, room (the disk's DiskSeedAnnotation): the
// ISO keeps every other byte, its boot records and partition tables included. The installer
// reads the file as its config, and the install keeps it in the installed system's /oem.
func writeISOSeed(path string, userData []byte, room int) (err error) {
	cc := kairos.PadSeed(userData, room)
	if cc == nil { // isoSeedFits refused it first, naming what to make smaller
		return fmt.Errorf("the cloud-config needs %d bytes, and the installer ISO holds %d", seedNeeds(userData), room)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	off, err := kairos.ISOConfigExtent(f, st.Size(), room)
	if err != nil {
		return fmt.Errorf("the installer ISO: %w", err)
	}
	head := make([]byte, len(cloudConfigHeader))
	if _, err := f.ReadAt(head, off); err != nil {
		return fmt.Errorf("the installer ISO: %w", err)
	}
	if string(head) != cloudConfigHeader {
		return errors.New("the installer ISO: its /config.yaml is not a cloud-config: not as Stowage publishes it")
	}
	if _, err := f.WriteAt(cc, off); err != nil {
		return err
	}
	return f.Sync()
}

// isoSeedFits refuses a cloud-config the installer ISO's room for it (its /config.yaml's bytes)
// cannot hold, naming the file inputs it carries (files) to give smaller, else what else makes it
// large.
func isoSeedFits(userData []byte, room int, files []string) error {
	if kairos.PadSeed(userData, room) != nil {
		return nil
	}
	fix := "give fewer --add-host entries or a smaller --registry-ca bundle"
	if len(files) > 0 {
		fix = fmt.Sprintf("give smaller files for %s; an optional one can be left out and given over SSH once the machine answers, with `install --set-file`", strings.Join(files, ", "))
	}
	return fmt.Errorf("the cloud-config needs %d bytes, and the installer ISO holds %d: %s", seedNeeds(userData), room, fix)
}

// seedNeeds is the bytes the cloud-config userData takes of the ISO's room: itself, ended by a
// newline.
func seedNeeds(userData []byte) int {
	if len(userData) > 0 && userData[len(userData)-1] != '\n' {
		return len(userData) + 1
	}
	return len(userData)
}

// installerISO writes the installer ISO at iso, as downloaded, with the cloud-config userData
// written into it (writeISOSeed, room its disk's DiskSeedAnnotation), as dst of mode: renamed, so
// that dst is never a half-written ISO.
func installerISO(iso, dst string, userData []byte, room int, mode os.FileMode) error {
	if err := writeISOSeed(iso, userData, room); err != nil {
		return err
	}
	if err := os.Chmod(iso, mode); err != nil {
		return err
	}
	return os.Rename(iso, dst)
}

// fileSHA256 is the hex SHA-256 of the file at path, read as a stream.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
