package twitchapp

import (
	"errors"

	gogui "github.com/go-gui-org/go-gui/gui"

	"github.com/ygelfand/libcountertop/pkg/display/icons"
	"github.com/ygelfand/libcountertop/pkg/display/style"
	"github.com/ygelfand/libcountertop/pkg/display/widgets"
	"github.com/ygelfand/libcountertop/pkg/media/twitch"
	"github.com/ygelfand/libcountertop/pkg/say"
)

// twitchPurple is Twitch's brand colour, used for the sign-in mark.
var twitchPurple = gogui.RGB(0x91, 0x46, 0xff)

func (a *App) mark() gogui.View {
	st := gogui.CurrentTheme().TextStyleIconMedium
	st.Family, st.Size, st.Color = icons.Family, style.Reach()*1.6, twitchPurple
	return gogui.Label(icons.Glyph(icons.Named("mdi:twitch")), st)
}

func (a *App) signing(w *gogui.Window) gogui.View {
	code, asking, problem := a.o.Twitch.Code()
	page := widgets.SignIn{Mark: a.mark(), Title: say.T("twitch.signin.title")}
	switch {
	case asking:
		page.Note = say.T("twitch.asking")
	case problem != nil:
		page.Note = say.T("twitch.signin.failed")
		if errors.Is(problem, twitch.ErrExpired) {
			page.Note = say.T("twitch.signin.expired")
		}
		page.Actions = append(page.Actions, widgets.SignInAction{
			ID: "twitch-signin-again", Label: say.T("twitch.signin.again"), Primary: true,
			Do: a.o.Twitch.SignIn,
		})
	default:
		page.Go, page.Site, page.Enter = say.T("twitch.signin.go"), code.URL,
			say.T("twitch.signin.enter")
		page.Code, page.Waiting, page.Link = code.Code, say.T("twitch.signin.waiting"), code.QR
	}
	page.Actions = append(page.Actions, widgets.SignInAction{
		ID: "twitch-signin-cancel", Label: say.T("common.actions.cancel"),
		Do: a.o.Twitch.CancelSignIn,
	})
	return a.o.UI.SignIn(w, page)
}

func centered(views ...gogui.View) gogui.View {
	return gogui.Column(gogui.ContainerCfg{
		Sizing: gogui.FillFill, Padding: gogui.PaddingLarge, Spacing: gogui.SpacingLarge,
		HAlign: gogui.HAlignCenter, VAlign: gogui.VAlignMiddle, Content: views,
	})
}
