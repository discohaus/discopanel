package minecraft

import (
	"fmt"
	"strings"
)

// First protocol supporting 24-bit hex chat colors
const HexChatProtocol = 735

// 24-bit RGB color for chat text
type RGB struct{ R, G, B uint8 }

// Parses #rrggbb hex color or returns white
func Hex(s string) RGB {
	var c RGB
	if _, err := fmt.Sscanf(s, "#%02x%02x%02x", &c.R, &c.G, &c.B); err != nil {
		return RGB{R: 255, G: 255, B: 255}
	}
	return c
}

// Formats color as a lowercase hex string
func (c RGB) hex() string {
	return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
}

// Linearly interpolates between two RGB colors
func lerp(a, b RGB, t float64) RGB {
	mix := func(x, y uint8) uint8 {
		return uint8(float64(x) + (float64(y)-float64(x))*t + 0.5)
	}
	return RGB{R: mix(a.R, b.R), G: mix(a.G, b.G), B: mix(a.B, b.B)}
}

// Samples a multi-stop RGB gradient at position t
func gradientAt(stops []RGB, t float64) RGB {
	switch {
	case len(stops) == 0:
		return RGB{R: 255, G: 255, B: 255}
	case len(stops) == 1 || t <= 0:
		return stops[0]
	case t >= 1:
		return stops[len(stops)-1]
	}
	seg := t * float64(len(stops)-1)
	i := int(seg)
	return lerp(stops[i], stops[i+1], seg-float64(i))
}

// Styled text run with solid or gradient color
type Span struct {
	Text       string
	Stops      []RGB
	Bold       bool
	Italic     bool
	Obfuscated bool
}

// Styled chat message renderable as JSON or legacy codes
type Text []Span

// Creates a solid-colored text span
func Solid(text string, color RGB) Span {
	return Span{Text: text, Stops: []RGB{color}}
}

// Creates a gradient-colored text span
func Fade(text string, stops ...RGB) Span {
	return Span{Text: text, Stops: stops}
}

// Creates an uncolored text span
func Plain(text string) Span {
	return Span{Text: text}
}

// Renders text as hex JSON or legacy section codes
func (t Text) Render(protocol int) map[string]any {
	if protocol >= HexChatProtocol {
		return t.Component()
	}
	return map[string]any{"text": t.Legacy()}
}

// Builds a JSON chat component with hex colors
func (t Text) Component() map[string]any {
	extras := make([]map[string]any, 0, len(t))
	for _, span := range t {
		extras = append(extras, span.parts()...)
	}
	return map[string]any{"text": "", "extra": extras}
}

// Splits a span into adjacent same-colored component parts
func (sp Span) parts() []map[string]any {
	runes := []rune(sp.Text)
	if len(runes) == 0 {
		return nil
	}
	var out []map[string]any
	var buf strings.Builder
	current := ""
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		part := map[string]any{"text": buf.String()}
		if current != "" {
			part["color"] = current
		}
		sp.mark(part)
		out = append(out, part)
		buf.Reset()
	}
	for i, r := range runes {
		color := ""
		if len(sp.Stops) > 0 {
			at := 0.0
			if len(runes) > 1 {
				at = float64(i) / float64(len(runes)-1)
			}
			color = gradientAt(sp.Stops, at).hex()
		}
		if color != current {
			flush()
			current = color
		}
		buf.WriteRune(r)
	}
	flush()
	return out
}

// Applies bold, italic, and obfuscated flags to component
func (sp Span) mark(part map[string]any) {
	if sp.Bold {
		part["bold"] = true
	}
	if sp.Italic {
		part["italic"] = true
	}
	if sp.Obfuscated {
		part["obfuscated"] = true
	}
}

// Legacy 16-color Minecraft chat palette
var legacyPalette = []struct {
	code rune
	c    RGB
}{
	{'0', RGB{R: 0, G: 0, B: 0}},
	{'1', RGB{R: 0, G: 0, B: 170}},
	{'2', RGB{R: 0, G: 170, B: 0}},
	{'3', RGB{R: 0, G: 170, B: 170}},
	{'4', RGB{R: 170, G: 0, B: 0}},
	{'5', RGB{R: 170, G: 0, B: 170}},
	{'6', RGB{R: 255, G: 170, B: 0}},
	{'7', RGB{R: 170, G: 170, B: 170}},
	{'8', RGB{R: 85, G: 85, B: 85}},
	{'9', RGB{R: 85, G: 85, B: 255}},
	{'a', RGB{R: 85, G: 255, B: 85}},
	{'b', RGB{R: 85, G: 255, B: 255}},
	{'c', RGB{R: 255, G: 85, B: 85}},
	{'d', RGB{R: 255, G: 85, B: 255}},
	{'e', RGB{R: 255, G: 255, B: 85}},
	{'f', RGB{R: 255, G: 255, B: 255}},
}

// Finds the nearest legacy color code by RGB distance
func nearestLegacy(c RGB) rune {
	best := 'f'
	bestDist := 1 << 30
	for _, entry := range legacyPalette {
		dr := int(entry.c.R) - int(c.R)
		dg := int(entry.c.G) - int(c.G)
		db := int(entry.c.B) - int(c.B)
		d := dr*dr + dg*dg + db*db
		if d < bestDist {
			best, bestDist = entry.code, d
		}
	}
	return best
}

// Renders styled text using legacy section formatting codes
func (t Text) Legacy() string {
	var b strings.Builder
	for _, sp := range t {
		prefix := sp.legacyPrefix()
		for i, line := range strings.Split(sp.Text, "\n") {
			if i > 0 {
				b.WriteString("\n")
			}
			if line == "" {
				continue
			}
			b.WriteString(prefix)
			b.WriteString(line)
		}
	}
	return b.String()
}

// Builds legacy section color and style prefix for span
func (sp Span) legacyPrefix() string {
	var b strings.Builder
	if len(sp.Stops) == 0 {
		b.WriteString("§r")
	} else {
		b.WriteString("§")
		b.WriteRune(nearestLegacy(gradientAt(sp.Stops, 0.5)))
	}
	if sp.Bold {
		b.WriteString("§l")
	}
	if sp.Italic {
		b.WriteString("§o")
	}
	if sp.Obfuscated {
		b.WriteString("§k")
	}
	return b.String()
}
