package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"
)

// Visual theme for the interactive GHDrive setup TUI (charmbracelet/huh + lipgloss).
var (
	tuiAccent   = lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#60A5FA"}
	tuiMuted    = lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	tuiDanger   = lipgloss.AdaptiveColor{Light: "#DC2626", Dark: "#F87171"}
	tuiSuccess  = lipgloss.AdaptiveColor{Light: "#059669", Dark: "#34D399"}
	tuiWarning  = lipgloss.AdaptiveColor{Light: "#D97706", Dark: "#FBBF24"}
	tuiBorder   = lipgloss.AdaptiveColor{Light: "#CBD5E1", Dark: "#334155"}
	tuiTitleSty = lipgloss.NewStyle().
			Bold(true).
			Foreground(tuiAccent)
	tuiStepSty = lipgloss.NewStyle().
			Bold(true).
			Foreground(tuiAccent).
			MarginTop(1)
	tuiNoteSty = lipgloss.NewStyle().
			Foreground(tuiMuted)
	tuiSuccessSty = lipgloss.NewStyle().
			Bold(true).
			Foreground(tuiSuccess)
	tuiWarnSty = lipgloss.NewStyle().
			Foreground(tuiWarning)
	tuiCardSty = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(tuiBorder).
			Padding(0, 1).
			MarginTop(1).
			MarginBottom(1)
	tuiErrCardSty = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(tuiDanger).
			Padding(0, 1).
			MarginTop(1).
			MarginBottom(1)
)

type tuiPrompter struct {
	out   io.Writer
	inFD  int
	theme *huh.Theme
}

func newTUIPrompter(out io.Writer, inFD int) *tuiPrompter {
	return &tuiPrompter{
		out:   out,
		inFD:  inFD,
		theme: huh.ThemeCharm(),
	}
}

// termWidth returns the usable terminal width, clamped for clean rendering on
// narrow phone screens (Termux) and wide desktop monitors alike.
func (t *tuiPrompter) termWidth() int {
	w, _, err := term.GetSize(t.inFD)
	if err != nil || w <= 0 {
		w, _, err = term.GetSize(int(os.Stderr.Fd()))
	}
	if err != nil || w <= 0 {
		return 72
	}
	if w > 80 {
		return 80
	}
	if w < 28 {
		return 28
	}
	return w
}

// cardContentWidth returns the text width inside a bordered card with 1-cell
// left/right border and 1-cell left/right padding.
func (t *tuiPrompter) cardContentWidth() int {
	inner := t.termWidth() - 4
	if inner < 20 {
		return 20
	}
	return inner
}

func (t *tuiPrompter) mapErr(err error) error {
	if errors.Is(err, huh.ErrUserAborted) {
		return ErrSetupAborted
	}
	return err
}

func (t *tuiPrompter) Banner(title, subtitle string) {
	w := t.cardContentWidth()
	body := tuiTitleSty.Render(title)
	if subtitle != "" {
		body += "\n" + tuiNoteSty.Width(w).Render(subtitle)
	}
	fmt.Fprintln(t.out, tuiCardSty.Width(w).Render(body))
}

func (t *tuiPrompter) Step(label string) {
	fmt.Fprintln(t.out, tuiStepSty.Width(t.termWidth()).Render(label))
}

func (t *tuiPrompter) Note(text string) {
	fmt.Fprintln(t.out, tuiNoteSty.Width(t.termWidth()).Render(text))
}

func (t *tuiPrompter) Success(text string) {
	fmt.Fprintln(t.out, tuiSuccessSty.Width(t.termWidth()).Render("✓ "+text))
}

func (t *tuiPrompter) Warning(text string) {
	fmt.Fprintln(t.out, tuiWarnSty.Width(t.termWidth()).Render("! "+text))
}

func (t *tuiPrompter) ErrorCard(headline, hint string) {
	w := t.cardContentWidth()
	head := lipgloss.NewStyle().Bold(true).Foreground(tuiDanger).Width(w).Render("✗ " + headline)
	body := head
	if hint != "" {
		body += "\n" + tuiNoteSty.Width(w).Render(hint)
	}
	fmt.Fprintln(t.out, tuiErrCardSty.Width(w).Render(body))
}

func shortenHome(s string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return s
	}
	if strings.HasPrefix(s, home+"/") {
		return "~" + s[len(home):]
	}
	if s == home {
		return "~"
	}
	return s
}

func (t *tuiPrompter) SummaryCard(title string, rows [][2]string) {
	w := t.cardContentWidth()
	var lines []string
	lines = append(lines, tuiTitleSty.Render(title))
	lines = append(lines, "")

	// Stack key above value on narrow phone terminals so borders never break.
	if w < 58 {
		for _, r := range rows {
			val := shortenHome(r[1])
			lines = append(lines, tuiNoteSty.Render(r[0]))
			lines = append(lines, lipgloss.NewStyle().Width(w).Render("  "+val))
		}
	} else {
		maxK := 0
		for _, r := range rows {
			if len(r[0]) > maxK {
				maxK = len(r[0])
			}
		}
		valW := w - (maxK + 2)
		if valW < 16 {
			valW = 16
		}
		for _, r := range rows {
			key := fmt.Sprintf("%-*s", maxK+2, r[0])
			val := lipgloss.NewStyle().Width(valW).Render(shortenHome(r[1]))
			lines = append(lines, lipgloss.JoinHorizontal(lipgloss.Top, tuiNoteSty.Render(key), val))
		}
	}
	body := strings.Join(lines, "\n")
	fmt.Fprintln(t.out, tuiCardSty.Width(w).Render(body))
}

func (t *tuiPrompter) Input(title, desc, defaultVal, placeholder string, validate func(string) error) (string, error) {
	val := defaultVal
	field := huh.NewInput().
		Title(title).
		Value(&val)
	if desc != "" {
		field.Description(desc)
	}
	if placeholder != "" {
		field.Placeholder(placeholder)
	}
	if validate != nil {
		field.Validate(func(s string) error {
			return validate(strings.TrimSpace(s))
		})
	}
	form := huh.NewForm(huh.NewGroup(field)).
		WithTheme(t.theme).
		WithWidth(t.termWidth())
	if err := form.Run(); err != nil {
		return "", t.mapErr(err)
	}
	return strings.TrimSpace(val), nil
}

func (t *tuiPrompter) Password(title, desc, placeholder string, validate func(string) error) ([]byte, error) {
	var val string
	field := huh.NewInput().
		Title(title).
		EchoMode(huh.EchoModePassword).
		Value(&val)
	if desc != "" {
		field.Description(desc)
	}
	if placeholder != "" {
		field.Placeholder(placeholder)
	}
	if validate != nil {
		field.Validate(validate)
	}
	form := huh.NewForm(huh.NewGroup(field)).
		WithTheme(t.theme).
		WithWidth(t.termWidth())
	if err := form.Run(); err != nil {
		return nil, t.mapErr(err)
	}
	return []byte(val), nil
}

func (t *tuiPrompter) Confirm(title string, defaultYes bool) (bool, error) {
	val := defaultYes
	field := huh.NewConfirm().
		Title(title).
		Affirmative("Yes").
		Negative("No").
		Value(&val)
	form := huh.NewForm(huh.NewGroup(field)).
		WithTheme(t.theme).
		WithWidth(t.termWidth())
	if err := form.Run(); err != nil {
		return false, t.mapErr(err)
	}
	return val, nil
}

func (t *tuiPrompter) Choose(title string, options []Choice, defaultKey string) (string, error) {
	opts := make([]huh.Option[string], 0, len(options))
	for _, o := range options {
		label := o.Label
		if o.Key == defaultKey {
			label += " (recommended)"
		}
		opts = append(opts, huh.NewOption(label, strings.ToLower(o.Key)))
	}
	val := strings.ToLower(defaultKey)
	field := huh.NewSelect[string]().
		Title(title).
		Options(opts...).
		Value(&val)
	form := huh.NewForm(huh.NewGroup(field)).
		WithTheme(t.theme).
		WithWidth(t.termWidth())
	if err := form.Run(); err != nil {
		return "", t.mapErr(err)
	}
	return val, nil
}
