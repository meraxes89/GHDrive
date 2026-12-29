package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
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
			Padding(0, 2).
			MarginTop(1).
			MarginBottom(1)
	tuiErrCardSty = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(tuiDanger).
			Padding(0, 2).
			MarginTop(1).
			MarginBottom(1)
)

type tuiPrompter struct {
	out   io.Writer
	theme *huh.Theme
}

func newTUIPrompter(out io.Writer) *tuiPrompter {
	return &tuiPrompter{
		out:   out,
		theme: huh.ThemeCharm(),
	}
}

func (t *tuiPrompter) mapErr(err error) error {
	if errors.Is(err, huh.ErrUserAborted) {
		return ErrSetupAborted
	}
	return err
}

func (t *tuiPrompter) Banner(title, subtitle string) {
	body := tuiTitleSty.Render(title)
	if subtitle != "" {
		body += "\n" + tuiNoteSty.Render(subtitle)
	}
	fmt.Fprintln(t.out, tuiCardSty.Render(body))
}

func (t *tuiPrompter) Step(label string) {
	fmt.Fprintln(t.out, tuiStepSty.Render(label))
}

func (t *tuiPrompter) Note(text string) {
	fmt.Fprintln(t.out, tuiNoteSty.Render(text))
}

func (t *tuiPrompter) Success(text string) {
	fmt.Fprintln(t.out, tuiSuccessSty.Render("✓ "+text))
}

func (t *tuiPrompter) Warning(text string) {
	fmt.Fprintln(t.out, tuiWarnSty.Render("! "+text))
}

func (t *tuiPrompter) ErrorCard(headline, hint string) {
	head := lipgloss.NewStyle().Bold(true).Foreground(tuiDanger).Render("✗ " + headline)
	body := head
	if hint != "" {
		body += "\n" + tuiNoteSty.Render(hint)
	}
	fmt.Fprintln(t.out, tuiErrCardSty.Render(body))
}

func (t *tuiPrompter) SummaryCard(title string, rows [][2]string) {
	var b strings.Builder
	b.WriteString(tuiTitleSty.Render(title))
	b.WriteByte('\n')
	maxK := 0
	for _, r := range rows {
		if len(r[0]) > maxK {
			maxK = len(r[0])
		}
	}
	for _, r := range rows {
		key := fmt.Sprintf("%-*s", maxK+2, r[0])
		b.WriteString("\n" + tuiNoteSty.Render(key) + r[1])
	}
	fmt.Fprintln(t.out, tuiCardSty.Render(b.String()))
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
	form := huh.NewForm(huh.NewGroup(field)).WithTheme(t.theme)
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
	form := huh.NewForm(huh.NewGroup(field)).WithTheme(t.theme)
	if err := form.Run(); err != nil {
		return nil, t.mapErr(err)
	}
	out := []byte(val)
	return out, nil
}

func (t *tuiPrompter) Confirm(title string, defaultYes bool) (bool, error) {
	val := defaultYes
	field := huh.NewConfirm().
		Title(title).
		Affirmative("Yes").
		Negative("No").
		Value(&val)
	form := huh.NewForm(huh.NewGroup(field)).WithTheme(t.theme)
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
	form := huh.NewForm(huh.NewGroup(field)).WithTheme(t.theme)
	if err := form.Run(); err != nil {
		return "", t.mapErr(err)
	}
	return val, nil
}
