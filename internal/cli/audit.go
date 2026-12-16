package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/ui"
)

func auditCmd(o *options) *cobra.Command {
	var channel, failOn, db string
	var revision int
	var all, osOnly, sarif bool
	c := &cobra.Command{
		Use:   "audit [<version>]",
		Short: "Check a release's SBOMs are attested by a trusted key and scan them for known vulnerabilities",
		Long:  sbom.AuditLong("stowage"),
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			gate := failOn == sbom.FailOnGate
			min, on := sbom.Severity(0), false
			if !gate {
				var err error
				if min, on, err = sbom.FailOn(failOn); err != nil {
					return err
				}
			}
			_, pub, err := o.openPublisher(cmd.Context(), &channel, readAccess)
			if err != nil {
				return err
			}
			v := ""
			if len(args) == 1 {
				v = args[0]
			}
			s, err := o.scanner(db)
			if err != nil {
				return err
			}
			wait := ui.New(o.err, o.json || sarif).Spin("auditing the release: its SBOMs read and scanned")
			pub.Log = wait
			rep, err := pub.Audit(cmd.Context(), channel, v, revision, *s, gate, osOnly)
			wait.Stop()
			if ng, ok := errors.AsType[*sbom.NoGateError](err); ok {
				return refusedExit(o, install.Refused{Reason: ng.Error(), Fix: ng.Fix()})
			}
			if no, ok := errors.AsType[*sbom.NoOSError](err); ok {
				return refusedExit(o, install.Refused{Reason: no.Error(), Fix: no.Fix()})
			}
			if err != nil {
				return err
			}
			verdict := rep.Verdict(min, on)
			if gate {
				verdict = rep.GateVerdict()
			}
			rep.SetFails(verdict)
			rep.GateRun, rep.Again = gate, install.AuditAgain(cmd, args)
			switch {
			case o.json:
				err = rep.JSON(o.out)
			case sarif:
				err = rep.SARIF(o.out, o.buildVersion)
			case all:
				err = rep.PrintAllTo(ui.New(o.out, false))
			default:
				err = rep.PrintTo(ui.New(o.out, false))
			}
			if err != nil {
				return err
			}
			return verdict
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "channel (default: the one that moves latest, else the first)")
	c.Flags().IntVar(&revision, "revision", 1, "package revision (with <version>)")
	c.Flags().StringVar(&failOn, "fail-on", "none", "exit non-zero on a vulnerability at or above this severity: none, negligible, low, medium, high, critical; or gate: where the release's audit gate, run now, refuses (its level, fixable findings alone when it counts those)")
	c.Flags().StringVar(&db, "db", "", "a grype database archive to scan with, for a host that does not reach grype's servers")
	c.Flags().BoolVar(&all, "all", false, "print every finding, each advisory in each file, not the verdict and what needs attention alone")
	c.Flags().BoolVar(&osOnly, "os", false, "audit the VM's OS alone (the OS bundle and its disks), which the audit leaves out without it")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	c.Flags().BoolVar(&sarif, "sarif", false, sbom.SARIFUsage)
	c.MarkFlagsMutuallyExclusive("all", "json", "sarif")
	return c
}

// scanner is the publisher's grype, which stowage audit and the audit gate run: its database kept
// in the user's cache (~/.cache/stowage/grype), or imported from db.
func (o *options) scanner(db string) (*sbom.Scanner, error) {
	cache, err := o.userCacheDir()
	if err != nil {
		return nil, err
	}
	return &sbom.Scanner{Docker: o.docker(), Image: o.scannerImage, Cache: filepath.Join(cache, "stowage", "grype"),
		User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), DB: db}, nil
}

func (o *options) docker() sbom.Docker {
	if o.dockerRun != nil {
		return o.dockerRun
	}
	return sbom.DockerCLI
}

// exportLine prints an artifact sbom export wrote: its name in a column of 12, its digest, its
// SBOM's path and its VEX's.
func exportLine(p ui.Printer, dir string, a sbom.Exported) {
	p.Field(12, a.Name, a.Digest+"  "+filepath.Join(dir, a.File)+sbom.VEXText(dir, a))
}

func sbomCmd(o *options) *cobra.Command {
	root := &cobra.Command{Use: "sbom", Short: "A release's SBOMs (SPDX), attested by the release key"}
	var channel string
	var revision int
	export := &cobra.Command{
		Use:   "export [<version>] DIR",
		Short: "Write each artifact's SBOM and VEX, verified, into DIR, with index.json naming them",
		Long:  sbom.ExportLong("stowage"),
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, pub, err := o.openPublisher(cmd.Context(), &channel, readAccess)
			if err != nil {
				return err
			}
			v, dir := "", args[len(args)-1]
			if len(args) == 2 {
				v = args[0]
			}
			wait := ui.New(o.err, false).Spin("exporting the release's SBOMs")
			pub.Log = wait
			idx, err := pub.ExportSBOMs(cmd.Context(), channel, v, revision, dir)
			wait.Stop()
			out := ui.New(o.out, false)
			for _, a := range idx.Artifacts {
				if a.File != "" {
					exportLine(out, dir, a)
				}
			}
			return err
		},
	}
	export.Flags().StringVar(&channel, "channel", "", "channel (default: the one that moves latest, else the first)")
	export.Flags().IntVar(&revision, "revision", 1, "package revision (with <version>)")
	root.AddCommand(export)
	return root
}
