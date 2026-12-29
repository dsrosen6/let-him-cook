package run

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	zeroWidthNonJoiner = '\u200c'
	zeroWidthJoiner    = '\u200d'
	textStyle          = '\ufe0e'
	emojiStyle         = '\ufe0f'
	keycap             = '\u20e3'
)

// isInvisible says whether a character leaves nothing on the page.
func isInvisible(r rune) bool {
	switch {
	case unicode.IsSpace(r), unicode.Is(unicode.Prepended_Concatenation_Mark, r):
		return false
	case r >= 0x13430 && r <= 0x1343f: // these arrange hieroglyphs
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// isOfUse says whether an invisible character changes how the ones around it look, as
// in an emoji made of several or in Persian. It has to stand alone there.
func isOfUse(before, r, after rune) bool {
	switch r {
	case zeroWidthJoiner, zeroWidthNonJoiner:
		return before >= utf8.RuneSelf && (!isInvisible(before) || before == emojiStyle) &&
			after >= utf8.RuneSelf && after != utf8.RuneError && !isInvisible(after)
	case textStyle, emojiStyle:
		return !isInvisible(before) && (before >= utf8.RuneSelf || after == keycap)
	}
	return false
}

// eachInvisible calls the function with the place of each invisible character that is
// of no use.
func eachInvisible(text []byte, found func(from, to int)) {
	before := rune(0)
	for at := 0; at < len(text); {
		r, size := utf8.DecodeRune(text[at:])
		if isInvisible(r) {
			if after, _ := utf8.DecodeRune(text[at+size:]); !isOfUse(before, r, after) {
				found(at, at+size)
			}
		}
		before = r
		at += size
	}
}

// withoutInvisible returns a text that isn't Markdown, such as a title, without its
// invisible characters, and says whether there were any.
func withoutInvisible(written string) (string, kinds) {
	var shown strings.Builder
	var found kinds
	last := 0
	eachInvisible([]byte(written), func(from, to int) {
		shown.WriteString(written[last:from])
		last, found = to, invisibles
	})
	shown.WriteString(written[last:])
	return shown.String(), found
}

var writtenEntity = regexp.MustCompile(`&(?:#\d+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);`)

// hideInvisible hides invisible characters, also those written as an entity. In code
// an entity shows as it is written, and after a backslash too.
func (c *cleaning) hideInvisible(readings []*reading) {
	eachInvisible(c.source, func(from, to int) { c.hide(from, to, invisibles) })
	for _, m := range writtenEntity.FindAllIndex(c.source, -1) {
		if strings.ContainsFunc(html.UnescapeString(string(c.source[m[0]:m[1]])), func(r rune) bool { return !isInvisible(r) }) {
			continue
		}
		before := c.source[:m[0]]
		escaped := (len(before)-len(bytes.TrimRight(before, `\`)))%2 == 1
		for _, r := range readings {
			if isHTML := r.html[m[0]] == '&'; isHTML || !escaped && !r.code[m[0]] {
				c.hide(m[0], m[1], invisibles)
			}
		}
	}
}

// formulaColor finds where a formula sets a color, with the model and the color.
var formulaColor = regexp.MustCompile(`\\(?:(?:text)?color\s*(?:\[\s*(\w+)\s*\])?|definecolor\s*\{[^{}]*\}\s*\{\s*(\w+)\s*\})\s*\{([^{}]*)\}`)

// findFormulas looks for formulas in the color of the page.
func (c *cleaning) findFormulas(readings []*reading) {
	for _, m := range formulaColor.FindAllSubmatchIndex(c.source, -1) {
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return string(c.source[m[2*i]:m[2*i+1]])
		}
		if c.hidden[m[0]] || !isBackground(group(1)+group(2), group(3)) {
			continue
		}
		for _, r := range readings {
			if r.inFormula(c.source, m[0], m[1]) {
				c.found |= faintFormulas
			}
		}
	}
}

// inFormula says whether a part of the text can be in a formula, which is between
// dollar signs or in a block of its own.
func (r *reading) inFormula(source []byte, from, to int) bool {
	for _, block := range r.math {
		if from >= block.Start && from < block.Stop {
			return true
		}
	}
	return !r.code[from] && bytes.IndexByte(source[:from], '$') >= 0 && bytes.IndexByte(source[to:], '$') >= 0
}

var (
	// backgrounds are those of GitHub's page in its light and dark themes.
	backgrounds = [][3]float64{{255, 255, 255}, {13, 17, 23}, {33, 40, 48}}
	// namedColors are the ones close to these.
	namedColors = setOf(`white snow ivory azure mintcream ghostwhite floralwhite whitesmoke aliceblue
		seashell honeydew oldlace lavenderblush black transparent`)
	// hslColor holds the lightness, which alone makes a color white or black.
	hslColor = regexp.MustCompile(`^hsla?\([^,\s]+[,\s]+[^,\s]+[,\s]+([\d.]+)%`)
)

// isBackground says whether a color can't be told from one of the backgrounds.
func isBackground(model, color string) bool {
	color = strings.ToLower(strings.TrimSpace(color))
	if namedColors[color] {
		return true
	}
	if found := hslColor.FindStringSubmatch(color); found != nil {
		lightness, err := strconv.ParseFloat(found[1], 64)
		return err == nil && (lightness > 95 || lightness < 5)
	}
	var parts []string
	base, scale := 10, 1.0
	digits, isHex := strings.CutPrefix(color, "#")
	switch {
	case isHex || model == "HTML":
		switch len(digits) { // the last part of four is how opaque it is
		case 4:
			digits = digits[:3]
		case 8:
			digits = digits[:6]
		}
		if len(digits) == 3 {
			digits = strings.Join([]string{digits[:1], digits[:1], digits[1:2], digits[1:2], digits[2:], digits[2:]}, "")
		}
		if len(digits) != 6 {
			return false
		}
		parts, base = []string{digits[:2], digits[2:4], digits[4:]}, 16
	case model == "rgb":
		parts, scale = strings.Split(color, ","), 255
	case model == "RGB":
		parts = strings.Split(color, ",")
	case model == "gray":
		parts, scale = []string{color, color, color}, 255
	case strings.HasPrefix(color, "rgb(") && strings.HasSuffix(color, ")"):
		parts = strings.Split(color[len("rgb("):len(color)-1], ",")
	}
	if len(parts) != 3 {
		return false
	}
	var is [3]float64
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if base == 16 {
			n, err := strconv.ParseUint(part, 16, 8)
			if err != nil {
				return false
			}
			is[i] = float64(n)
			continue
		}
		n, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return false
		}
		is[i] = n * scale
	}
	const close = 24
	for _, background := range backgrounds {
		near := true
		for i := range is {
			near = near && max(is[i]-background[i], background[i]-is[i]) < close
		}
		if near {
			return true
		}
	}
	return false
}
