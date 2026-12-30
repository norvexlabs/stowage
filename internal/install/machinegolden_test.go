package install

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var updateMachine = flag.Bool("update-machine", false, "rewrite testdata/machine/*.json")

// machineObjects are the machine interface's objects (docs/machine-interface.md), each written to
// testdata/machine/<name>.json with every field set, as the verb prints it (a list for a verb
// printing one, one line for oneLine): the keys a program reads, each with a value of its type,
// which a consumer's fake answers in that form.
var machineObjects = map[string]any{
	"describe":          Description{},
	"status-docker":     DockerStatus{},
	"status-k8s":        K8sReleaseStatus{},
	"status-vm":         Status{},
	"status-refused":    StatusRefused{},
	"result":            Result{},
	"updates":           Update{},
	"resolve":           Resolution{},
	"resolve-after":     ReleaseList{},
	"capabilities":      StowageCapabilities{},
	"fetch":             Fetched{},
	"vm-seed":           VMSeed{},
	"vm-host-key":       VMHostKey{},
	"vm-vsphere-power":  VSpherePower{},
	"kit-create":        IssuedKit{},
	"health":            Health{},
	"vm-ssh-allow":      SSHAllow{},
	"vm-network":        Network{},
	"vm-uplinks":        Uplinks{},
	"vm-lan":            LANs{},
	"vm-seed-disk-only": VMDiskSet{},
	"vm-ps":             []Service{},
	"vm-event":          oneLine{Event{}},
	"backup-status":     BackupStatus{},
	"backup-settings":   BackupSettings{},
	"backup-list":       []BackupObject{},
	"backup-remove":     BackupRemoval{},
	"schema":            SchemaReport{},
}

// oneLine is an object printed as one line, compact, as `events --json` prints each entry.
type oneLine struct{ v any }

// The machine interface's objects as files, made from their types: a field added to one changes
// its file in the same change, so the files never drift from what the installer prints.
func TestMachineObjectsAsFiles(t *testing.T) {
	t.Parallel()
	for name, zero := range machineObjects {
		line, compact := zero.(oneLine)
		if compact {
			zero = line.v
		}
		v := reflect.New(reflect.TypeOf(zero)).Elem()
		fill(t, name, v)
		var got bytes.Buffer
		if compact {
			raw, err := json.Marshal(v.Interface())
			if err != nil {
				t.Fatal(err)
			}
			got.Write(append(raw, '\n'))
		} else if err := printJSON(&got, v.Interface()); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join("testdata", "machine", name+".json")
		if *updateMachine {
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, got.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%v (-update-machine writes it)", err)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Errorf("%s:\n%s\nwant (%s; -update-machine rewrites it):\n%s", name, got.Bytes(), file, want)
		}
	}
	// Every file is one of these objects'.
	files, err := filepath.Glob(filepath.Join("testdata", "machine", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if _, ok := machineObjects[strings.TrimSuffix(filepath.Base(f), ".json")]; !ok {
			t.Errorf("%s is no machine object's: remove it", f)
		}
	}
}

// machineTime is the time every time field of a machine object's file holds.
var machineTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// fill sets every exported field of v: a string to its JSON key, a number to 1, a bool to true, a
// slice to one element, a map to one key, a pointer to a filled value. A kind it cannot fill fails
// the test, so no field is left out of the file unseen.
func fill(t *testing.T, path string, v reflect.Value) {
	t.Helper()
	if v.Type() == reflect.TypeOf(time.Time{}) {
		v.Set(reflect.ValueOf(machineTime))
		return
	}
	if v.Type() == reflect.TypeOf(time.Duration(0)) {
		v.SetInt(int64(time.Hour))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(filepath.Base(path))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, path, v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(t, path, v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		k := reflect.New(v.Type().Key()).Elem()
		fill(t, path+"/key", k)
		e := reflect.New(v.Type().Elem()).Elem()
		fill(t, path, e)
		v.SetMapIndex(k, e)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			fill(t, path+"/"+name, v.Field(i))
		}
	default:
		t.Errorf("%s: a %s, which a machine object's file cannot show", path, v.Kind())
	}
}
