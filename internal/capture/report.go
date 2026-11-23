package capture

import (
	"fmt"
	"strings"
)

// Markdown renders the capture report (capture/report.md): first the
// uncertainties (low then medium confidence), then the reliable deductions.
func (r *Result) Markdown() string {
	var b strings.Builder
	b.WriteString("# Capture report\n\n")
	if r.Profile != nil {
		fmt.Fprintf(&b, "Deduced profile: `%s` (source `capture`).\n\n", r.Profile.Name)
	} else {
		b.WriteString("No profile produced (see the uncertainties).\n\n")
	}
	fmt.Fprintf(&b, "- HTTP requests: %d\n- UDP announces: %d\n", r.HTTPRequests, r.UDPAnnounces)
	if r.PeerID.Pattern != "" {
		prefix := fmt.Sprintf("%q", string(r.PeerID.Prefix))
		if !printable(r.PeerID.Prefix) {
			prefix = fmt.Sprintf("hex %x", r.PeerID.Prefix)
		}
		fmt.Fprintf(&b, "- peer_id: prefix %s, suffix `%s`", prefix, r.PeerID.Pattern)
		if r.PeerID.Checksum != "" {
			fmt.Fprintf(&b, " + checksum %s", r.PeerID.Checksum)
		}
		fmt.Fprintf(&b, ", scope `%s` (confidence %s)\n", r.PeerID.Scope, r.PeerID.Confidence)
	}
	if r.HasKey {
		fmt.Fprintf(&b, "- key: `%s`, scope `%s` (confidence %s)\n", r.Key.Pattern, r.Key.Scope, r.Key.Confidence)
	} else {
		b.WriteString("- key: no key in the HTTP announces\n")
	}

	section := func(title string, confs ...Confidence) {
		var rows []Finding
		for _, f := range r.Findings {
			for _, c := range confs {
				if f.Confidence == c {
					rows = append(rows, f)
				}
			}
		}
		if len(rows) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n\n| Field | Confidence | Detail |\n|---|---|---|\n", title)
		for _, f := range rows {
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n", f.Field, f.Confidence, strings.ReplaceAll(f.Message, "|", `\|`))
		}
	}
	section("Uncertainties (to check before using the profile)", ConfLow, ConfMedium)
	section("Reliable deductions", ConfHigh)

	if len(r.Lint) > 0 {
		b.WriteString("\n## Linter (`seedmirage check-profile`)\n\n")
		for _, f := range r.Lint {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	} else if r.Profile != nil {
		b.WriteString("\n## Linter (`seedmirage check-profile`)\n\nok\n")
	}
	return b.String()
}
