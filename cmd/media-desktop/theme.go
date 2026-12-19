package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/kubai087/kubai-icons/packages/mygo/line"
)

const (
	ctrlHeight float32 = 32
	ctrlRadius float32 = 7
)

// appPalette establishes clear 3-layer tonal separation (canvas vs surface vs pill track).
type appPalette struct {
	dark        bool
	canvas      ui.Color // main gallery backdrop (slightly darker than cards)
	surface     ui.Color // toolbar, sidebar, cards, inspector
	track       ui.Color // segmented tab track & soft pills
	hover       ui.Color
	border      ui.Color
	borderDash  ui.Color
	text        ui.Color
	textMuted   ui.Color
	caption     ui.Color
	accent      ui.Color
	accentHover ui.Color
	accentInk   ui.Color
	selBg       ui.Color
	selInk      ui.Color
	danger      ui.Color
	success     ui.Color
	cardShadow  ui.Color
	badgeBg     ui.Color
	badgeInk    ui.Color
	dropOverlay ui.Color
}

func paletteFor(dark bool) appPalette {
	if dark {
		return appPalette{
			dark:        true,
			canvas:      ui.Hex("#0e1016"),
			surface:     ui.Hex("#161922"),
			track:       ui.Hex("#202532"),
			hover:       ui.Hex("#262c3c"),
			border:      ui.RGBA(255, 255, 255, 0.08),
			borderDash:  ui.RGBA(255, 255, 255, 0.14),
			text:        ui.Hex("#edf0f5"),
			textMuted:   ui.Hex("#9aa4b3"),
			caption:     ui.Hex("#7c8596"),
			accent:      ui.Hex("#6c9aef"),
			accentHover: ui.Hex("#5a8ae6"),
			accentInk:   ui.Hex("#0b1220"),
			selBg:       ui.Hex("#212b3e"),
			selInk:      ui.Hex("#a8c3f7"),
			danger:      ui.Hex("#f25a5a"),
			success:     ui.Hex("#4ade80"),
			cardShadow:  ui.RGBA(0, 0, 0, 0.28),
			badgeBg:     ui.RGBA(10, 12, 18, 0.78),
			badgeInk:    ui.Hex("#f5f7fb"),
			dropOverlay: ui.RGBA(108, 154, 239, 0.14),
		}
	}
	return appPalette{
		dark:        false,
		canvas:      ui.Hex("#f1f3f6"),
		surface:     ui.Hex("#ffffff"),
		track:       ui.Hex("#eef0f4"),
		hover:       ui.Hex("#e7eaf0"),
		border:      ui.Hex("#e2e6ec"),
		borderDash:  ui.Hex("#cbd2dc"),
		text:        ui.Hex("#17202f"),
		textMuted:   ui.Hex("#5a6474"),
		caption:     ui.Hex("#8690a0"),
		accent:      ui.Hex("#4176e6"),
		accentHover: ui.Hex("#3568d4"),
		accentInk:   ui.Hex("#ffffff"),
		selBg:       ui.Hex("#e8f0fe"),
		selInk:      ui.Hex("#2554b8"),
		danger:      ui.Hex("#dc2626"),
		success:     ui.Hex("#16a34a"),
		cardShadow:  ui.RGBA(15, 23, 42, 0.06),
		badgeBg:     ui.RGBA(15, 23, 42, 0.72),
		badgeInk:    ui.Hex("#ffffff"),
		dropOverlay: ui.RGBA(65, 118, 230, 0.08),
	}
}

func applyAppTheme(c *ui.Context) appPalette {
	p := paletteFor(c.Theme().Dark)
	t := *c.Theme().WithAccent(p.accent)
	t.Background = p.surface
	t.Surface = p.surface
	t.SurfaceHover = p.hover
	t.SurfacePressed = p.track
	t.Border = p.border
	t.Text = p.text
	t.TextMuted = p.textMuted
	t.Accent = p.accent
	t.AccentHover = p.accentHover
	t.AccentText = p.accentInk
	t.Selection = p.selBg
	t.Danger = p.danger
	t.Success = p.success
	t.Radius = ctrlRadius
	t.Spacing = 3.5
	t.Scrollbar = p.textMuted.Alpha(0.28)
	t.ScrollbarWidth = 6
	t.ScrollbarStyle = ui.ScrollbarStyle{
		TrackWidth: 10,
		ThumbWidth: 5,
		Radius:     5,
		MinLength:  24,
	}
	t.Focus = p.accent.Alpha(0.55)
	t.FocusRingWidth = 2
	t.FocusRingOffset = 1
	c.SetTheme(&t)
	return p
}

func lineIcon(c *ui.Context, ic *line.Icon, size float32, color ui.Color) {
	ic.View(c, line.Options{
		Size:        size,
		Color:       color,
		StrokeWidth: 1.75,
		Still:       true,
	})
}

// iconBtn renders a crisp unified 32x32 borderless ghost icon button.
func iconBtn(c *ui.Context, p appPalette, key string, ic *line.Icon, size float32, color ui.Color, tip string) ui.Element {
	el := ui.Row(c.Key(key)).Size(ctrlHeight, ctrlHeight).Center().AlignItems(ui.Center).Radius(ctrlRadius).Cursor(ui.CursorPointer)
	if tip != "" {
		el.Tooltip(tip)
	}
	if el.Hovered() {
		el.Background(p.track)
	}
	el.Children(func() {
		lineIcon(c, ic, size, color)
	})
	return el
}

// miniIconBtn renders a 24x24 subtle section action button.
func miniIconBtn(c *ui.Context, p appPalette, key string, ic *line.Icon, size float32, color ui.Color, tip string) bool {
	el := ui.Row(c.Key(key)).Size(24, 24).Center().AlignItems(ui.Center).Radius(5).Cursor(ui.CursorPointer)
	if tip != "" {
		el.Tooltip(tip)
	}
	if el.Hovered() {
		el.Background(p.track)
	}
	return el.Children(func() {
		lineIcon(c, ic, size, color)
	}).Clicked()
}

// secondaryBtn renders a unified 32px neutral button.
func secondaryBtn(c *ui.Context, p appPalette, key string, ic *line.Icon, label string, tip string) ui.Element {
	el := ui.Row(c.Key(key)).Height(ctrlHeight).Center().AlignItems(ui.Center).Gap(5).Padding(0, 12).Radius(ctrlRadius).Background(p.surface).Border(1, p.border).Cursor(ui.CursorPointer)
	if tip != "" {
		el.Tooltip(tip)
	}
	if el.Hovered() {
		el.Background(p.track)
	}
	el.Children(func() {
		if ic != nil {
			lineIcon(c, ic, 13, p.textMuted)
		}
		ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(p.text).SingleLine()
	})
	return el
}

// primaryBtn renders a unified 32px primary action button.
func primaryBtn(c *ui.Context, p appPalette, key string, ic *line.Icon, label string, tip string) bool {
	el := ui.Row(c.Key(key)).Height(ctrlHeight).Center().AlignItems(ui.Center).Gap(5).Padding(0, 14).Radius(ctrlRadius).Background(p.accent).Cursor(ui.CursorPointer)
	if tip != "" {
		el.Tooltip(tip)
	}
	if el.Hovered() {
		el.Background(p.accentHover)
	}
	return el.Children(func() {
		if ic != nil {
			lineIcon(c, ic, 13, p.accentInk)
		}
		ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(p.accentInk).SingleLine()
	}).Clicked()
}

// linkBtn renders a quiet text link action.
func linkBtn(c *ui.Context, p appPalette, key string, ic *line.Icon, label string) bool {
	col := p.textMuted
	el := ui.Row(c.Key(key)).Height(ctrlHeight).Center().AlignItems(ui.Center).Gap(5).Padding(0, 10).Radius(ctrlRadius).Cursor(ui.CursorPointer)
	if el.Hovered() {
		col = p.text
		el.Background(p.track)
	}
	return el.Children(func() {
		if ic != nil {
			lineIcon(c, ic, 13, col)
		}
		ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(col).SingleLine()
	}).Clicked()
}

// segTabs renders a unified 32px segmented tab control.
func segTabs(c *ui.Context, p appPalette, key string, active *int, labels ...string) bool {
	changed := false
	ui.Row(c.Key(key)).Height(ctrlHeight).AlignItems(ui.Center).Gap(2).Padding(3).Radius(ctrlRadius).Background(p.track).Children(func() {
		for i, lbl := range labels {
			idx := i
			sel := *active == idx
			el := ui.Row(c.Key(key+"-"+lbl)).Height(ctrlHeight-6).Center().AlignItems(ui.Center).Padding(0, 11).Radius(ctrlRadius - 2).Cursor(ui.CursorPointer)
			col := p.textMuted
			w := 400
			if sel {
				el.Background(p.surface).Shadow(0, 1, 2, 0, p.cardShadow)
				col = p.text
				w = 500
			} else if el.Hovered() {
				col = p.text
			}
			if el.Children(func() {
				ui.Text(c, lbl).FontSize(12).FontWeight(w).TextColor(col).SingleLine()
			}).Clicked() && !sel {
				*active = idx
				changed = true
			}
		}
	})
	return changed
}

// navRow renders a sleek sidebar item with optional count pill and context menu hook.
func navRow(c *ui.Context, p appPalette, key string, ic *line.Icon, label string, count string, active bool, offline bool) ui.Element {
	textCol := p.text
	iconCol := p.textMuted
	if active {
		textCol = p.selInk
		iconCol = p.selInk
	}
	if offline {
		textCol = p.danger
		iconCol = p.danger
	}
	el := ui.Row(c.Key(key)).FillWidth().Height(32).AlignItems(ui.Center).Gap(8).Padding(0, 9).Radius(ctrlRadius).Cursor(ui.CursorPointer)
	if active {
		el.Background(p.selBg)
	} else if el.Hovered() {
		el.Background(p.track)
	}
	el.Children(func() {
		if ic != nil {
			lineIcon(c, ic, 14, iconCol)
		}
		w := 400
		if active {
			w = 500
		}
		ui.Text(c, label).FontSize(12).FontWeight(w).TextColor(textCol).SingleLine().Grow(1)
		if count != "" {
			bg := p.track
			ink := p.caption
			if active {
				bg = p.surface.Alpha(0.8)
				ink = p.selInk
			}
			ui.Row(c).Padding(1, 6).Radius(8).Background(bg).Children(func() {
				ui.Text(c, count).FontSize(10).FontWeight(500).TextColor(ink).SingleLine()
			})
		}
	})
	return el
}

func filterChip(c *ui.Context, p appPalette, key string, ic *line.Icon, label string) bool {
	el := ui.Row(c.Key(key)).Height(24).Center().AlignItems(ui.Center).Gap(4).Padding(0, 8).Radius(12).Background(p.surface).Border(1, p.border).Cursor(ui.CursorPointer)
	if el.Hovered() {
		el.Background(p.track)
	}
	return el.Children(func() {
		lineIcon(c, ic, 11, p.textMuted)
		ui.Text(c, label).FontSize(11).FontWeight(500).TextColor(p.text).SingleLine()
		lineIcon(c, line.X(), 11, p.caption)
	}).Clicked()
}

func sectionLabel(c *ui.Context, p appPalette, text string, right func()) {
	ui.Row(c).FillWidth().Height(24).AlignItems(ui.Center).Padding(0, 8, 0, 9).Gap(4).Children(func() {
		ui.Text(c, text).FontSize(11).FontWeight(600).TextColor(p.caption)
		ui.Spacer(c)
		if right != nil {
			right()
		}
	})
}

func metaRow(c *ui.Context, p appPalette, ic *line.Icon, val string) {
	ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
		lineIcon(c, ic, 12, p.caption)
		ui.Text(c, val).FontSize(11).TextColor(p.textMuted).Grow(1)
	})
}
