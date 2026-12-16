package publish

import (
	"context"
	"errors"
	"fmt"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
)

// Audit checks a release as Verify does, then reads the SBOM each of its images and its installer
// carries — or, when os (audit --os), its VM OS (the OS bundle and its disks) alone — attested by
// a trusted key, and scans it with s: an artifact without one is in the report as not audited.
// The gate record its installer carries marks the findings its allowances accept
// (sbom.ApplyGate); needGate (--fail-on gate) refuses, before any scan, a release that carries
// none (sbom.NoGateError) or one that cannot be read. os on a release without a VM OS is refused.
func (p *Publisher) Audit(ctx context.Context, channel, v string, revision int, s sbom.Scanner, needGate, os bool) (*sbom.Report, error) {
	if !p.signed() {
		return nil, errors.New("the project signs no release (signing): its releases carry no SBOM to audit")
	}
	r, err := p.Verify(ctx, channel, v, revision)
	if err != nil {
		return nil, err
	}
	targets, err := p.auditTargets(ctx, r.Manifest.Artifacts)
	if err != nil {
		return nil, err
	}
	m := r.Manifest
	if os && !sbom.HasOS(targets) {
		return nil, &sbom.NoOSError{Release: fmt.Sprintf("%s %s (revision %d)", m.Name, m.ProjectVersion, m.Revision)}
	}
	gate, note, err := sbom.GateOf(ctx, p.gateRecord, targets, needGate, fmt.Sprintf("%s %s (revision %d)", m.Name, m.ProjectVersion, m.Revision), m.StowageVersion, p.logf)
	if err != nil {
		return nil, err
	}
	rep, err := sbom.Audit(ctx, p.attestation, p.vex, s, sbom.Scoped(targets, os), p.logf)
	if err != nil {
		return nil, err
	}
	rep.Project, rep.Version, rep.Revision, rep.Channel, rep.Tag = m.Name, m.ProjectVersion, m.Revision, m.Channel, m.Tag
	rep.OS, rep.OSLeftOut, rep.GateNote = os, !os && sbom.HasOS(targets), note
	if gate != nil {
		if err := sbom.ApplyGate(&rep, gate, p.Now()); err != nil {
			return nil, err
		}
	}
	return &rep, nil
}

// ExportSBOMs checks a release as Verify does, then writes the SBOM each of its images, its
// installer and its OS bundle carries, attested by a trusted key, into dir with its index.
func (p *Publisher) ExportSBOMs(ctx context.Context, channel, v string, revision int, dir string) (sbom.Index, error) {
	if !p.signed() {
		return sbom.Index{}, errors.New("the project signs no release (signing): its releases carry no SBOM")
	}
	r, err := p.Verify(ctx, channel, v, revision)
	if err != nil {
		return sbom.Index{}, err
	}
	targets, err := p.auditTargets(ctx, r.Manifest.Artifacts)
	if err != nil {
		return sbom.Index{}, err
	}
	m := r.Manifest
	return sbom.Export(ctx, p.attestation, p.vex, targets, dir, sbom.Index{Project: m.Name, Version: m.ProjectVersion, Revision: m.Revision, Channel: m.Channel, Tag: m.Tag})
}

// auditTargets are the artifacts of a that carry an SBOM, each image of the installer's index with
// its own after the installer (sbom.WithEntries).
func (p *Publisher) auditTargets(ctx context.Context, a release.Artifacts) ([]sbom.Target, error) {
	targets, err := sbom.Targets(p.Project.Spec.Registry.Prefix, p.Project.Spec.Name, a)
	if err != nil {
		return nil, err
	}
	return sbom.WithEntries(ctx, targets, sbom.RegistryEntries(p.Registry)), nil
}
