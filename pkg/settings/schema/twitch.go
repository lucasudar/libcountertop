package schema

// Twitch is the Twitch app's sign-in and its own choices, all made on the app.
type Twitch struct {
	Device  string `json:"device,omitempty"`
	Access  string `json:"access,omitempty"`
	Refresh string `json:"refresh,omitempty"`
	User    string `json:"user,omitempty"`
	Login   string `json:"login,omitempty"`
	Name    string `json:"name,omitempty"`
	Quality string `json:"quality,omitempty"`
	Chat    string `json:"chat,omitempty"`
	AdBlock string `json:"adblock,omitempty"`
	Points  string `json:"points,omitempty"`
}

func (t Twitch) SignedIn() bool { return t.Access != "" && t.User != "" }

// The on/off choices are on until turned off.

func (t Twitch) ChatOn() bool { return t.Chat != "off" }

func (t Twitch) AdBlockOn() bool { return t.AdBlock != "off" }

func (t Twitch) PointsOn() bool { return t.Points != "off" }
