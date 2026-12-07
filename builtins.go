package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// A builtin override. Return handled=false to fall through to real orka3
// (optionally with rewritten args).
type builtin struct {
	name string // "image list"
	desc string
	run  func(ctx *runCtx, args []string) (handled bool, newArgs []string, err error)
}

type runCtx struct {
	ctx context.Context
	cfg *Config
	ns  string // namespace from -n/--namespace, may be ""
	out io.Writer
	err io.Writer
}

var builtins = []builtin{
	{"image list", "list images from Harbor (shortnames) instead of local storage", overrideImageList},
	{"vm deploy", "resolve --image shortnames against Harbor", overrideImageFlag},
	{"vm-config create", "resolve --image shortnames against Harbor", overrideImageFlag},
}

// ---- image list ------------------------------------------------------------

func overrideImageList(rc *runCtx, args []string) (bool, []string, error) {
	args, local := popBoolFlag(args, "--local")
	if local {
		return false, args, nil // `orkaee image list --local` == real orka3
	}
	args, all := popBoolFlag(args, "--all", "-a")
	args, refresh := popBoolFlag(args, "--refresh")
	args, project, _ := popValueFlag(args, "--project")
	args, output, _ := popValueFlag(args, "-o", "--output")
	if _, _, _, ok := flagValue(args, "-h"); ok || contains(args, "-h") || contains(args, "--help") {
		fmt.Fprint(rc.out, imageListHelp)
		return true, nil, nil
	}
	filters := positional(args) // names / substrings to filter on

	forcePrompt = true // explicit Harbor command: always offer setup if creds are missing
	imgs, label, err := loadCatalog(rc.ctx, rc.cfg, rc.ns, refresh)
	if err != nil {
		return false, nil, fmt.Errorf("%w\n(use `orkaee image list --local` for the cluster's local images)", err)
	}
	var rows []Image
	for _, im := range imgs {
		if project != "" && im.Project != project {
			continue
		}
		if len(filters) > 0 && !matchesAny(im, filters) {
			continue
		}
		rows = append(rows, im)
	}

	switch output {
	case "json":
		b, _ := json.MarshalIndent(rows, "", "  ")
		fmt.Fprintln(rc.out, string(b))
	default:
		if len(rows) == 0 {
			fmt.Fprintf(rc.err, "no images found in %s\n", label)
		} else {
			printImageTable(rc.out, rows, output == "wide")
			fmt.Fprintf(rc.err, "\nDeploy with: orka3 vm deploy -i <IMAGE>   (e.g. -i %s)\n", rows[0].ShortName())
		}
	}
	if all {
		fmt.Fprintln(rc.out, "\nLOCAL (cluster storage):")
		// Fall through: real orka3 prints the local list (args after "image list").
		var nsArgs []string
		if rc.ns != "" {
			nsArgs = []string{"-n", rc.ns}
		}
		return false, nsArgs, nil
	}
	return true, nil, nil
}

func printImageTable(w io.Writer, rows []Image, wide bool) {
	tw := tabwriter.NewWriter(w, 0, 4, 3, ' ', 0)
	if wide {
		fmt.Fprintln(tw, "IMAGE\tPROJECT\tARCH\tSIZE\tPUSHED\tDIGEST\tREF")
	} else {
		fmt.Fprintln(tw, "IMAGE\tPROJECT\tARCH\tSIZE\tPUSHED")
	}
	for _, r := range rows {
		line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s", r.ShortName(), r.Project, dash(r.Arch), humanSize(r.Size), ago(r.PushTime))
		if wide {
			d := r.Digest
			if len(d) > 19 {
				d = d[:19]
			}
			line += "\t" + d + "\t" + r.Ref
		}
		fmt.Fprintln(tw, line)
	}
	tw.Flush()
}

const imageListHelp = `orkaee image list  (overrides: orka3 image list)

Lists images in Harbor with deployable shortnames.

Usage: orkaee image list [FILTER ...] [--project P] [-o wide|json] [--refresh] [--local] [--all]

  FILTER      substring match on repo/tag
  --project   only this Harbor project
  -o wide     add digest and full reference; -o json for scripting
  --refresh   bypass the catalog cache
  --local     run the real "orka3 image list" (cluster-local images)
  --all       Harbor list followed by the local list
`

// ---- --image shortname resolution (vm deploy, vm-config create) -------------

func overrideImageFlag(rc *runCtx, args []string) (bool, []string, error) {
	if os.Getenv("ORKAEE_NO_RESOLVE") != "" {
		return false, args, nil
	}
	val, idx, joined, ok := flagValue(args, "-i", "--image")
	if ok && looksLikeFullRef(val) {
		ensureECRFresh(rc, val) // a pasted ECR reference gets the same token care
	}
	if !ok || val == "" || looksLikeFullRef(val) {
		return false, args, nil
	}
	imgs, _, err := loadCatalog(rc.ctx, rc.cfg, rc.ns, false)
	if err != nil {
		// Don't block deploying a cluster-local image just because Harbor is unreachable.
		fmt.Fprintf(rc.err, "orkaee: Harbor lookup skipped (%s); passing %q to orka3 as-is\n", firstLine(err.Error()), val)
		return false, args, nil
	}
	im, err := resolveShortName(imgs, val)
	if err != nil {
		return false, nil, err
	}
	if im == nil {
		debugf("%q not in Harbor; passing through", val)
		return false, args, nil
	}
	fmt.Fprintf(rc.err, "orkaee: %s -> %s\n", val, im.Ref)
	ensureECRFresh(rc, im.Ref)
	return false, replaceFlagValue(args, idx, joined, im.Ref), nil
}

// ---- small helpers ---------------------------------------------------------

func positional(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			if valueFlags[args[i]] && !strings.Contains(args[i], "=") {
				i++
			}
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func matchesAny(im Image, filters []string) bool {
	hay := strings.ToLower(im.Key() + ":" + im.Tag)
	for _, f := range filters {
		if strings.Contains(hay, strings.ToLower(f)) {
			return true
		}
	}
	return false
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func humanSize(n int64) string {
	const u = 1024
	if n < u {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(u), 0
	for m := n / u; m >= u; m /= u {
		div *= u
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 90*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2006-01-02")
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}
