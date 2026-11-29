package twitchapp

import (
	"log/slog"
	"strings"

	goglyph "github.com/go-gui-org/go-glyph"
	gogui "github.com/go-gui-org/go-gui/gui"

	"github.com/ygelfand/libcountertop/pkg/display/style"
	"github.com/ygelfand/libcountertop/pkg/media/twitch"
	"github.com/ygelfand/libcountertop/pkg/runtime/safe"
	"github.com/ygelfand/libcountertop/pkg/say"
	"github.com/ygelfand/libcountertop/pkg/settings/schema"
)

const (
	chatShare  = 0.3
	chatHeight = 0.72
	chatShown  = 14
)

// VideoLayer draws Twitch's part over the video page: chat on the side, a note such as
// claimed points, and, while the controls show, the player's settings. It is nil when
// the video is not a Twitch stream.
func (a *App) VideoLayer(w *gogui.Window, vw, vh int, shown bool) gogui.View {
	p := a.o.Twitch.Player()
	it, ok := p.Now()
	if !ok {
		return nil
	}
	c := a.o.Twitch.Settings()
	var layers []gogui.View
	// The chat steps aside while the controls and the dock show.
	if it.Type == "live" && c.ChatOn() && !shown {
		if v := a.chatPanel(vw, vh); v != nil {
			layers = append(layers, v)
		}
	}
	if note := p.Toast(); note != "" {
		layers = append(layers, a.toast(note))
	}
	if shown {
		layers = append(layers, a.gear(it))
	}
	if len(layers) == 0 {
		return nil
	}
	return gogui.Column(gogui.ContainerCfg{
		Float: true, FloatAnchor: gogui.FloatTopLeft, FloatTieOff: gogui.FloatTopLeft,
		Width: float32(vw), Height: float32(vh), Sizing: gogui.FixedFixed,
		Padding: gogui.NoPadding, Content: []gogui.View{gogui.Stack(gogui.ContainerCfg{
			Sizing: gogui.FillFill, Padding: gogui.NoPadding, Content: layers,
		})},
	})
}

func (a *App) chatPanel(vw, vh int) gogui.View {
	lines := a.o.Twitch.Player().Chat().Lines()
	if len(lines) > chatShown {
		lines = lines[len(lines)-chatShown:]
	}
	width := float32(vw) * chatShare
	body := gogui.CurrentTheme().Cfg.TextStyleDef
	body.Size *= 0.8
	body.Color = gogui.RGB(0xef, 0xef, 0xf1)
	rows := make([]gogui.View, 0, len(lines))
	for _, m := range lines {
		name := body
		name.Color = hex(m.Color)
		name.Typeface = goglyph.TypefaceBold
		text := body
		sep := ": "
		if m.Action {
			text.Color, sep = name.Color, " "
			text.Typeface = goglyph.TypefaceItalic
		}
		rows = append(rows, gogui.Row(gogui.ContainerCfg{
			Width: width - style.Reach()*0.4, Sizing: gogui.FixedFit, Padding: gogui.NoPadding,
			Spacing: gogui.SpacingSmall, VAlign: gogui.VAlignTop,
			Content: []gogui.View{
				gogui.Label(m.Name+strings.TrimSpace(sep), name),
				gogui.Text(gogui.TextCfg{Text: m.Text, TextStyle: text, Mode: gogui.TextModeWrap}),
			},
		}))
	}
	if len(rows) == 0 {
		quiet := body
		quiet.Color = gogui.RGB(0xad, 0xad, 0xb8)
		rows = append(rows, gogui.Label(say.T("twitch.chat.waiting"), quiet))
	}
	return gogui.Column(gogui.ContainerCfg{
		Float: true, FloatAnchor: gogui.FloatTopRight, FloatTieOff: gogui.FloatTopRight,
		FloatOffsetY: float32(vh) * 0.04,
		Width:        width, Height: float32(vh) * chatHeight, Sizing: gogui.FixedFixed,
		Padding: gogui.PaddingMedium, Spacing: gogui.SpacingSmall, Clip: true,
		VAlign: gogui.VAlignBottom, Radius: gogui.RadiusMedium,
		Color:   gogui.RGBA(0x0e, 0x0e, 0x10, 0xa8),
		Content: rows,
	})
}

func (a *App) toast(text string) gogui.View {
	st := gogui.CurrentTheme().Cfg.TextStyleDef
	st.Color = gogui.RGB(0xff, 0xff, 0xff)
	return gogui.Row(gogui.ContainerCfg{
		Float: true, FloatAnchor: gogui.FloatTopCenter, FloatTieOff: gogui.FloatTopCenter,
		FloatOffsetY: style.Reach() * 0.3, Sizing: gogui.FitFit, Padding: gogui.PaddingMedium,
		Radius: gogui.RadiusLarge, Color: twitchPurple,
		Content: []gogui.View{gogui.Label(text, st)},
	})
}

// gear opens the player's settings: quality, chat, ad blocking and points.
func (a *App) gear(it twitch.Item) gogui.View {
	a.mu.Lock()
	open := a.sheet
	a.mu.Unlock()
	views := []gogui.View{a.chip("twitch-gear", "mdi:tune-variant", say.T("twitch.player"), open, func() {
		a.mu.Lock()
		a.sheet = !a.sheet
		a.mu.Unlock()
		a.redraw()
	})}
	if open {
		views = append(views, a.sheetView(it))
	}
	return gogui.Column(gogui.ContainerCfg{
		Float: true, FloatAnchor: gogui.FloatTopRight, FloatTieOff: gogui.FloatTopRight,
		FloatOffsetX: -style.Reach() * 1.9, FloatOffsetY: style.Reach() * 0.3,
		Sizing: gogui.FitFit, Padding: gogui.NoPadding, Spacing: gogui.SpacingSmall,
		HAlign: gogui.HAlignRight, Content: views,
	})
}

func (a *App) sheetView(it twitch.Item) gogui.View {
	s := a.o.Twitch
	c := s.Settings()
	label := gogui.CurrentTheme().Cfg.TextStyleDef
	label.Color = gogui.RGB(0xff, 0xff, 0xff)
	var rows []gogui.View
	if qs := s.Player().Qualities(); len(qs) > 1 {
		rows = append(rows, gogui.Label(say.T("twitch.quality"), label))
		chips := []gogui.View{a.chip("twitch-quality-auto", "", say.T("twitch.auto"),
			c.Quality == "", func() {
				s.Choose(func(t *schema.Twitch) { t.Quality = "" })
				a.restart(it)
			})}
		for i, q := range qs {
			on := q.Name == c.Quality
			chips = append(chips, a.chip("twitch-quality-"+itoa(i), "", q.Name, on, func() {
				s.Choose(func(t *schema.Twitch) { t.Quality = q.Name })
				a.restart(it)
			}))
		}
		rows = append(rows, gogui.Wrap(gogui.ContainerCfg{
			Sizing: gogui.FitFit, Padding: gogui.NoPadding, Spacing: gogui.SpacingSmall,
			Content: chips,
		}))
	}
	toggles := []gogui.View{}
	if it.Type == "live" {
		toggles = append(toggles,
			a.chip("twitch-chat", "mdi:chat-outline", say.T("twitch.chat"), c.ChatOn(), func() {
				on := !c.ChatOn()
				s.Choose(func(t *schema.Twitch) { t.Chat = onOff(on) })
				if on {
					s.Player().Chat().Join(it.Login)
				} else {
					s.Player().Chat().Join("")
				}
			}),
			a.chip("twitch-adblock", "mdi:shield-check-outline", say.T("twitch.adblock"),
				c.AdBlockOn(), func() {
					s.Choose(func(t *schema.Twitch) { t.AdBlock = onOff(!c.AdBlockOn()) })
					a.restart(it)
				}),
		)
		if s.SignedIn() {
			toggles = append(toggles, a.chip("twitch-points", "mdi:gift-outline",
				say.T("twitch.points"), c.PointsOn(), func() {
					s.Choose(func(t *schema.Twitch) { t.Points = onOff(!c.PointsOn()) })
					a.restart(it)
				}))
		}
	}
	if len(toggles) > 0 {
		rows = append(rows, gogui.Wrap(gogui.ContainerCfg{
			Sizing: gogui.FitFit, Padding: gogui.NoPadding, Spacing: gogui.SpacingSmall,
			Content: toggles,
		}))
	}
	return gogui.Column(gogui.ContainerCfg{
		Width: style.Reach() * 9, Sizing: gogui.FixedFit, Padding: gogui.PaddingMedium,
		Spacing: gogui.SpacingMedium, Radius: gogui.RadiusLarge,
		Color: gogui.RGBA(0x18, 0x18, 0x1b, 0xe6), Content: rows,
	})
}

// restart plays the stream again with the new choices.
func (a *App) restart(it twitch.Item) {
	a.mu.Lock()
	a.sheet = false
	a.mu.Unlock()
	safe.Go("twitch restart", func() {
		if err := a.o.Twitch.Play(it, it.Type == "vod"); err != nil {
			slog.Warn("twitch restart", "item", it.RatingKey, "err", err)
		}
	})
	a.redraw()
}

func hex(c string) gogui.Color {
	if len(c) != 7 {
		return twitchPurple
	}
	v := uint32(0)
	for _, r := range c[1:] {
		v <<= 4
		switch {
		case r >= '0' && r <= '9':
			v |= uint32(r - '0')
		case r >= 'a' && r <= 'f':
			v |= uint32(r-'a') + 10
		case r >= 'A' && r <= 'F':
			v |= uint32(r-'A') + 10
		}
	}
	return gogui.RGB(uint8(v>>16), uint8(v>>8), uint8(v))
}
