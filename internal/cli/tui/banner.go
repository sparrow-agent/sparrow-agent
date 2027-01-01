package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/selfupdate"
)

// This file builds the startup splash shown at the top of the transcript: the
// sparrow ASCII logo painted in a vertical gradient, with the session's
// basic configuration (model, provider, protocol, thinking effort, directory)
// laid out beside it. It is seeded once by withSession so it scrolls up as the
// conversation grows, like a shell's login banner.

// logoRows is the sparrow startup mark: the sparrow bird drawn one glyph per
// cell so its outline stays crisp in any terminal font and floats directly on
// the terminal background instead of sitting inside a filled tile.
var logoRows = []string{
	"    __",
	"   (o>",
	"   / \\",
}

// logoRampDark and logoRampLight shade the mark from head to tail with a warm
// sparrow feather gradient. The light variant uses deeper tones so the bird
// keeps its contrast on a bright terminal background.
var (
	logoRampDark  = []string{"#fbbf24", "#f59e0b", "#ea580c"}
	logoRampLight = []string{"#b45309", "#c2410c", "#9a3412"}
)

// renderLogo paints logoRows one glyph per cell, keeping each row's column
// layout intact and shading it from the theme's ramp. Blank cells stay spaces,
// so the mark floats on whatever background the terminal already has.
func renderLogo(theme Theme) string {
	ramp := logoRampDark
	if !theme.Dark {
		ramp = logoRampLight
	}
	var out strings.Builder
	for y, row := range logoRows {
		if y > 0 {
			out.WriteByte('\n')
		}
		for _, r := range row {
			if r == ' ' {
				out.WriteByte(' ')
				continue
			}
			c := ramp[y%len(ramp)]
			out.WriteString(lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(c)).Render(string(r)))
		}
	}
	return out.String()
}

// renderBanner paints the startup mark and joins it with a config panel showing
// the session basics. Its only I/O is a single cheap read of the local
// update-check cache (no network — CachedLatest); it never panics, so it is safe
// to build eagerly at startup.
func renderBanner(theme Theme, opts Options, cwd string) string {
	title := theme.Accent.Bold(true)
	label := theme.ToolBody
	value := theme.User

	rows := [][2]string{
		{"Version", firstNonEmpty(opts.Version, "dev")},
		{"Model", firstNonEmpty(opts.Model, "—")},
		{"Provider", firstNonEmpty(opts.ProviderName, "—")},
		{"Protocol", firstNonEmpty(provider.ProtocolLabel(opts.Protocol), "—")},
		{"Thinking", firstNonEmpty(string(opts.ThinkingLevel), "off")},
		{"Directory", firstNonEmpty(cwd, "—")},
	}

	// When the cached latest-release check says a newer version exists, append a
	// highlighted "→ vX.Y.Z" and an upgrade hint to the Version row. The check is
	// read from the local cache only (no network here); a background refresh keeps
	// it current for the next launch. dev/unparseable versions never trigger this.
	upgradeHint := ""
	if latest, _ := selfupdate.CachedLatest(); latest != "" {
		if avail, comparable := selfupdate.UpdateAvailable(opts.Version, latest); comparable && avail {
			newVer := theme.Warn.Bold(true).Render(latest)
			rows[0][1] = rows[0][1] + "  →  " + newVer
			upgradeHint = label.Render(strings.Repeat(" ", 11)) +
				lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("Run sparrow update to upgrade")
		}
	}

	var info strings.Builder
	info.WriteString(title.Render("sparrow") + "  " + theme.System.Render("Terminal AI coding assistant") + "\n\n")
	for i, r := range rows {
		if i > 0 {
			info.WriteByte('\n')
		}
		info.WriteString(label.Render(fmt.Sprintf("%-10s ", r[0])) + value.Render(r[1]))
	}
	if upgradeHint != "" {
		info.WriteString("\n" + upgradeHint)
	}

	return lipgloss.JoinHorizontal(lipgloss.Center, renderLogo(theme), "   ", info.String())
}

// firstNonEmpty returns s when it is non-empty, otherwise the fallback.
func firstNonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
