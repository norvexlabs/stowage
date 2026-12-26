package workflow

import (
	"path"
	"strings"
)

// What the templates read of a job.

type transfer struct{ ID, Part, Upload, Download string }

// Keep uploads j's part, Take downloads it.
func (v values) Keep(j job) transfer { return v.Take(j) }

// Take is j's part as a later job reads it.
func (v values) Take(j job) transfer {
	return transfer{ID: j.ID, Part: j.Part, Upload: v.Actions["upload"], Download: v.Actions["download"]}
}

// NeedsOf is the jobs j waits for: those whose parts it reads, and the untracked files', whose output
// it holds them to.
func (v values) NeedsOf(j job) string {
	var ids []string
	for _, n := range j.Needs {
		ids = append(ids, n.ID)
	}
	if v.OnDemand && (j.OnDemand || j.ID == "publish") || j.ID == "approve" {
		ids = append(ids, "tag") // whether disks are asked, or the tag may release
	}
	if len(v.Untracked) > 0 && j.ID != "approve" {
		ids = append(ids, "untracked")
	}
	if j.ID == "publish" || j.ID == "promote" {
		ids = append(ids, "approve")
	}
	return "[" + strings.Join(ids, ", ") + "]"
}

// DisksAsked is the expression of whether this run makes the disks made on demand: the variable's for a
// pushed tag, the person's for a run started by hand. The job tag alone reads it, so that every
// later job, run again included, has one answer.
func (values) DisksAsked() string {
	return "github.event_name == 'push' && vars." + DisksVariable + " == 'true' || github.event_name != 'push' && inputs.disks"
}

// Command is the stowage the jobs run, on the project's spec.
func (v values) Command() string {
	c := `stowage -C "` + v.Dir + `"`
	if v.Spec != path.Join(v.Dir, "stowage.yaml") {
		c += ` -f "` + v.Spec + `"`
	}
	return c
}

// FileHeader is the files' first line.
func (v values) FileHeader() string { return Header(v.Spec, v.Args) }

// Approved is the job approve: it waits for all publish takes, so what is approved is made.
func (v values) Approved() job {
	return job{ID: "approve", Needs: v.Published().Needs}
}

// Promoted is the job promote: it takes the release's values and what was read of its artifacts.
func (v values) Promoted() job {
	return job{ID: "promote", Needs: []job{v.Release, v.Inspect}}
}

// Inspected is the job inspect: it reads the images and the OS bundle, no disk.
func (v values) Inspected() job {
	j := v.Inspect
	j.Needs = append([]job{v.Release}, v.Images...)
	if v.OS != nil {
		j.Needs = append(j.Needs, *v.OS)
	}
	return j
}

// Published is the job publish: it takes every part.
func (v values) Published() job {
	return job{ID: "publish", Needs: append(append([]job{v.Release}, v.Builds...), v.Inspect)}
}
