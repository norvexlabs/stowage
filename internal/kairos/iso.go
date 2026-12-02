package kairos

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf16"
)

// isoSector is an ISO 9660 logical block; isoDescriptors bounds the volume descriptors read from
// sector 16 on, and isoRootMax a root directory's size.
const (
	isoSector      = 2048
	isoDescriptors = 32
	isoRootMax     = 1 << 20
)

// isoName is a directory record's identifier.
func isoName(rec []byte) []byte { return rec[33 : 33+int(rec[32])] }

// rockRidgeName is the POSIX name a directory record's Rock Ridge NM entry gives (the ISO 9660
// identifier may be shortened to 8.3), and whether it has one in the record itself.
func rockRidgeName(rec []byte) (string, bool) {
	su := 33 + int(rec[32])
	if rec[32]%2 == 0 {
		su++ // the identifier's padding byte
	}
	for su+4 <= len(rec) {
		l := int(rec[su+2])
		if l < 4 || su+l > len(rec) {
			return "", false
		}
		if string(rec[su:su+2]) == "NM" && l >= 5 && rec[su+4]&0x01 == 0 { // not continued
			return string(rec[su+5 : su+l]), true
		}
		su += l
	}
	return "", false
}

// ISOConfigExtent is the offset in the ISO 9660 image r (of size bytes) of its /config.yaml's
// data, of room bytes: one extent, which the root directory names (CONFIG.YAML;1, Rock Ridge
// names aside) and the Joliet tree's, when there is one, names too — an ISO whose trees hold two
// copies would boot with whichever its reader takes.
func ISOConfigExtent(r io.ReaderAt, size int64, room int) (int64, error) {
	var primary, joliet []byte // the root directories' records
	d := make([]byte, isoSector)
	for i := range isoDescriptors {
		if _, err := r.ReadAt(d, int64(16+i)*isoSector); err != nil {
			return 0, fmt.Errorf("volume descriptor %d: %w", i, err)
		}
		if string(d[1:6]) != "CD001" {
			return 0, errors.New("not an ISO 9660 image")
		}
		switch d[0] {
		case 1:
			primary = bytes.Clone(d[156:190])
		case 2:
			if e := string(d[88:91]); e == "%/@" || e == "%/C" || e == "%/E" {
				joliet = bytes.Clone(d[156:190])
			}
		case 255:
			if primary == nil {
				return 0, errors.New("no primary volume descriptor")
			}
			lba, n, err := isoFind(r, size, primary, func(rec []byte) bool {
				if nm, ok := rockRidgeName(rec); ok {
					return nm == "config.yaml"
				}
				return strings.EqualFold(strings.TrimSuffix(string(isoName(rec)), ";1"), "config.yaml")
			})
			if err != nil {
				return 0, err
			}
			if joliet != nil {
				jlba, jn, err := isoFind(r, size, joliet, func(rec []byte) bool {
					name := isoName(rec)
					if len(name)%2 != 0 {
						return false
					}
					u := make([]uint16, len(name)/2)
					for k := range u {
						u[k] = binary.BigEndian.Uint16(name[2*k:])
					}
					return strings.TrimSuffix(string(utf16.Decode(u)), ";1") == "config.yaml"
				})
				if err != nil {
					return 0, fmt.Errorf("its Joliet names: %w", err)
				}
				if jlba != lba || jn != n {
					return 0, errors.New("its /config.yaml is two files, by its ISO 9660 and its Joliet names")
				}
			}
			if n != int64(room) {
				return 0, fmt.Errorf("its /config.yaml is %d bytes, its disk records %d", n, room)
			}
			return lba * isoSector, nil
		}
	}
	return 0, errors.New("no volume descriptor set terminator")
}

// isoFind is the extent (its first block and its size in bytes) of the one file of the root
// directory whose record is root that match takes by its record, in r of size bytes.
func isoFind(r io.ReaderAt, size int64, root []byte, match func([]byte) bool) (int64, int64, error) {
	lba, n := int64(binary.LittleEndian.Uint32(root[2:])), int64(binary.LittleEndian.Uint32(root[10:]))
	if n <= 0 || n > isoRootMax || lba*isoSector+n > size {
		return 0, 0, fmt.Errorf("its root directory (block %d, %d bytes) is past the image's %d bytes or %d", lba, n, size, isoRootMax)
	}
	dir := make([]byte, n)
	if _, err := r.ReadAt(dir, lba*isoSector); err != nil {
		return 0, 0, fmt.Errorf("its root directory: %w", err)
	}
	found, flba, fn := 0, int64(0), int64(0)
	for i := 0; i < len(dir); {
		l := int(dir[i])
		if l == 0 { // the rest of the sector is padding
			i = (i/isoSector + 1) * isoSector
			continue
		}
		if l < 34 || i+l > len(dir) || 33+int(dir[i+32]) > l {
			return 0, 0, fmt.Errorf("its root directory holds a malformed record at byte %d", i)
		}
		rec := dir[i : i+l]
		i += l
		if rec[25]&0x02 != 0 || !match(rec) {
			continue // a directory, or another file
		}
		if rec[25]&0x80 != 0 {
			return 0, 0, errors.New("its /config.yaml is of several extents")
		}
		found++
		flba, fn = int64(binary.LittleEndian.Uint32(rec[2:])), int64(binary.LittleEndian.Uint32(rec[10:]))
	}
	switch {
	case found == 0:
		return 0, 0, errors.New("no /config.yaml: not as Stowage publishes it")
	case found > 1:
		return 0, 0, errors.New("its root directory names /config.yaml twice")
	case flba*isoSector+fn > size:
		return 0, 0, fmt.Errorf("its /config.yaml (block %d, %d bytes) is past the image's %d bytes", flba, fn, size)
	}
	return flba, fn, nil
}

// CheckISO refuses the installer ISO at path unless its /config.yaml is ISOConfig(stateMiB), as
// one extent its ISO 9660 and Joliet names share: the room `vm create --platform metal` writes a
// machine's cloud-config into, which the published disk records (SeedSlot). Checked before the
// ISO is published, so that a build writing the file otherwise (another auroraboot) fails the
// ship rather than every machine's vm create.
func CheckISO(path string, stateMiB int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	off, err := ISOConfigExtent(f, st.Size(), SeedSlot)
	if err != nil {
		return fmt.Errorf("the installer ISO: %w", err)
	}
	got := make([]byte, SeedSlot)
	if _, err := f.ReadAt(got, off); err != nil {
		return fmt.Errorf("the installer ISO: %w", err)
	}
	if !bytes.Equal(got, ISOConfig(stateMiB)) {
		return errors.New("the installer ISO: its /config.yaml is not the config it was built with")
	}
	return nil
}
