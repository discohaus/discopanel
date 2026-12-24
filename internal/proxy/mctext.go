package proxy

import (
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/discohaus/discopanel/pkg/mcproto"
	"github.com/discohaus/discopanel/pkg/mcproto/family"
	"github.com/discohaus/discopanel/pkg/minecraft"
)

// Color gradient palettes for Minecraft status and kick text
var (
	inkGhost = []minecraft.RGB{minecraft.Hex("#8e8ea6"), minecraft.Hex("#d8d8e8")}
	inkDream = []minecraft.RGB{minecraft.Hex("#7fb8ff"), minecraft.Hex("#c77dff")}
	inkSpark = []minecraft.RGB{minecraft.Hex("#7cff9e"), minecraft.Hex("#55ffe0")}
	inkEmber = []minecraft.RGB{minecraft.Hex("#ffd25f"), minecraft.Hex("#ff9c41")}
	inkAlarm = []minecraft.RGB{minecraft.Hex("#ff6b6b"), minecraft.Hex("#ffad5c")}
	inkParty = []minecraft.RGB{
		minecraft.Hex("#ff5fd2"), minecraft.Hex("#ffe156"), minecraft.Hex("#7cff6b"),
		minecraft.Hex("#5fd2ff"), minecraft.Hex("#c77dff"),
	}
)

// Shared RGB colors for proxy screens
var (
	inkGray  = minecraft.Hex("#aaaaaa")
	inkMuted = minecraft.Hex("#8e8ea6")
	inkFaint = minecraft.Hex("#55555f")
	inkWhite = minecraft.Hex("#ffffff")
)

// Placeholder UUID used in status hover lines
const sampleUUID = "00000000-0000-0000-0000-000000000000"

// Random subtitles shown for unknown hostnames
var emptySplashes = []string{
	"empty as a looted chest",
	"\"hmm\" - upset villager",
	"the beacon shines for no one",
	"echo... echo... echo...",
}

// Random subtitles shown while starting a server
var wakeChores = []string{
	"herding the chickens",
	"untangling the redstone",
	"waxing the copper",
	"teaching zombies to knock",
	"warming up the furnaces",
	"convincing the endermen to chill",
}

// Picks a random string from a slice
func pick(pool []string) string {
	return pool[rand.IntN(len(pool))]
}

// Rotates brand gradient colors on each status refresh
func discoSpin() []minecraft.RGB {
	step := int(time.Now().UnixMilli()/400) % len(inkParty)
	out := make([]minecraft.RGB, 0, len(inkParty)+1)
	out = append(out, inkParty[step:]...)
	out = append(out, inkParty[:step]...)
	return append(out, inkParty[step])
}

// Renders the DiscoPanel brand text spans
func brandSpans() []minecraft.Span {
	return []minecraft.Span{
		minecraft.Fade("disco", minecraft.Hex("#f8f8ff"), minecraft.Hex("#d9d9e8")),
		minecraft.Fade("panel", minecraft.Hex("#69ff8c"), minecraft.Hex("#2ee86b")),
	}
}

// Renders a colored divider line for kick screens
func sparkleRow() []minecraft.Span {
	spin := discoSpin()
	return []minecraft.Span{
		minecraft.Solid("✧ ", spin[0]),
		minecraft.Solid("✦ ", spin[1]),
		minecraft.Solid("✧", spin[2]),
	}
}

// Renders a bold gradient title span
func headline(text string, stops []minecraft.RGB) minecraft.Span {
	return minecraft.Span{Text: text, Stops: stops, Bold: true}
}

// Wraps disconnect message lines with dividers
func poster(spans ...minecraft.Span) minecraft.Text {
	t := minecraft.Text{}
	t = append(t, sparkleRow()...)
	t = append(t, minecraft.Plain("\n\n"))
	t = append(t, spans...)
	t = append(t, minecraft.Plain("\n\n"))
	return append(t, sparkleRow()...)
}

// Synthetic status ping response payload
type synthStatus struct {
	desc       any
	version    string
	maxPlayers int
	online     int
	favicon    string
	sample     []string
}

// Builds status response for unmatched hostnames
func statusUnknownHost(hostname string, protocol int) synthStatus {
	line := minecraft.Text{
		minecraft.Fade("✧ ", discoSpin()...),
		minecraft.Fade("nothing is playing at ", inkGhost...),
		{Text: hostname, Stops: []minecraft.RGB{inkWhite}, Bold: true},
		minecraft.Plain("\n"),
		minecraft.Solid("♪ ", minecraft.Hex("#c77dff")),
		{Text: pick(emptySplashes), Stops: []minecraft.RGB{inkMuted}, Italic: true},
		minecraft.Solid(" ~ ", inkFaint),
	}
	line = append(line, brandSpans()...)
	return synthStatus{
		desc:       line.Render(protocol),
		version:    "discopanel",
		maxPlayers: 0,
		favicon:    minecraft.DefaultFavicon(),
		sample: []string{
			"§7double check the address",
			"§7or grab it from §fdisco§apanel",
		},
	}
}

// Builds status response for a sleeping server
func statusSleeping(motd string, maxPlayers int, favicon string) synthStatus {
	return synthStatus{
		desc:       motd,
		version:    "zZz",
		maxPlayers: maxPlayers,
		favicon:    favicon,
		sample: []string{
			"§bthis server is sleeping",
			"§7join the game to wake it up",
		},
	}
}

// Builds status response for an offline server
func statusOffline(route Route) synthStatus {
	sample := []string{
		"§7this server is offline",
		"§7ask the owner to start it",
	}
	if route.Wakeable {
		sample = []string{
			"§7this server is off",
			"§7join to start it up",
		}
	}
	return synthStatus{
		desc:       route.Motd,
		version:    "offline",
		maxPlayers: route.MaxPlayers,
		favicon:    route.Favicon,
		sample:     sample,
	}
}

// Builds status response for a starting server
func statusStarting(route Route) synthStatus {
	return synthStatus{
		desc:       route.Motd,
		version:    "starting",
		maxPlayers: route.MaxPlayers,
		favicon:    route.Favicon,
		sample: []string{
			"§7the server is starting",
			"§7join again in a moment",
		},
	}
}

// Builds disconnect screen for unmatched hostnames
func kickUnknownHost(hostname string) minecraft.Text {
	spans := []minecraft.Span{
		headline("you found an empty server", inkGhost),
		minecraft.Plain("\n"),
		minecraft.Solid("nothing is running at ", inkGray),
		minecraft.Solid(hostname, inkWhite),
		minecraft.Plain("\n\n"),
		minecraft.Solid("grab the right address from ", inkGray),
	}
	spans = append(spans, brandSpans()...)
	spans = append(spans,
		minecraft.Plain("\n"),
		minecraft.Solid("then come back and jump in", inkFaint),
	)
	return poster(spans...)
}

// Builds disconnect screen when waking a server fails
func kickWakeFailed() minecraft.Text {
	return poster(
		headline("the server is waking up", inkDream),
		minecraft.Plain("\n"),
		minecraft.Solid("try again in a few seconds", inkGray),
	)
}

// Builds disconnect screen for an offline server
func kickOffline() minecraft.Text {
	spans := []minecraft.Span{
		headline("this server is offline", inkGhost),
		minecraft.Plain("\n"),
		minecraft.Solid("ask whoever runs it to start it in ", inkGray),
	}
	spans = append(spans, brandSpans()...)
	return poster(spans...)
}

// Builds disconnect screen after triggering server startup
func kickStarted() minecraft.Text {
	return poster(
		headline("the server is starting now", inkSpark),
		minecraft.Plain("\n"),
		minecraft.Span{Text: "( " + pick(wakeChores) + " )", Stops: []minecraft.RGB{inkMuted}, Italic: true},
		minecraft.Plain("\n\n"),
		minecraft.Solid("join again in about a minute", inkWhite),
	)
}

// Builds disconnect screen when server startup fails
func kickStartFailed() minecraft.Text {
	spans := []minecraft.Span{
		headline("the server couldn't start", inkAlarm),
		minecraft.Plain("\n"),
		minecraft.Solid("check ", inkGray),
	}
	spans = append(spans, brandSpans()...)
	spans = append(spans, minecraft.Solid(" to see what went wrong", inkGray))
	return poster(spans...)
}

// Builds disconnect screen while server is starting
func kickStillStarting() minecraft.Text {
	return poster(
		headline("the server is still starting", inkEmber),
		minecraft.Plain("\n"),
		minecraft.Solid("join again in a moment", inkGray),
	)
}

// Builds disconnect screen when backend is unreachable
func kickUnreachable() minecraft.Text {
	return poster(
		headline("this server isn't reachable right now", inkAlarm),
		minecraft.Plain("\n"),
		minecraft.Solid("try again in a moment", inkGray),
	)
}

// Builds disconnect screen when Mojang authentication fails
func kickAuthFailed() minecraft.Text {
	return poster(
		headline("we couldn't verify your account", inkAlarm),
		minecraft.Plain("\n"),
		minecraft.Solid("restart your game and join again", inkGray),
	)
}

// Builds disconnect screen listing supported lobby Minecraft versions
func kickHubVersion(protocol int32) minecraft.Text {
	newest := family.NewestProtocol()
	if protocol > newest {
		name, _ := mcproto.NewestVersionForProtocol(newest)
		yours := fmt.Sprintf("protocol %d", protocol)
		if v, ok := mcproto.NewestVersionForProtocol(protocol); ok {
			yours = "minecraft " + v
		}
		return poster(
			headline("this discopanel can't host "+yours+" yet", inkEmber),
			minecraft.Plain("\n"),
			minecraft.Solid("newest it speaks is minecraft "+name+", ask the owner to update discopanel", inkGray),
		)
	}
	floor, _ := mcproto.OldestVersionForProtocol(family.ModernFloor)
	return poster(
		headline("the lobby can't host your version", inkEmber),
		minecraft.Plain("\n"),
		minecraft.Solid("join with minecraft "+floor+" or newer", inkGray),
	)
}

// Builds disconnect screen when the lobby is full
func kickHubFull() minecraft.Text {
	return poster(
		headline("the lobby is full right now", inkEmber),
		minecraft.Plain("\n"),
		minecraft.Solid("try again in a moment", inkGray),
	)
}

// Builds disconnect screen for Minecraft version mismatch
func kickVersionMismatch(version string) minecraft.Text {
	return poster(
		headline("this world runs minecraft "+version, inkEmber),
		minecraft.Plain("\n"),
		minecraft.Solid("switch your game to "+version+" and join again", inkGray),
	)
}

// Builds disconnect screen when backend refuses connections
func kickNotAccepting() minecraft.Text {
	return poster(
		headline("the server isn't accepting connections yet", inkEmber),
		minecraft.Plain("\n"),
		minecraft.Solid("try again in a moment", inkGray),
	)
}
