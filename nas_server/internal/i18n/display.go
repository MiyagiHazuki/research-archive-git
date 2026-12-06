package i18n

// DisplayWidth is the number of terminal columns s occupies: the East Asian
// wide runes, which the Chinese catalogs use for words and fullwidth
// punctuation, take two columns and every other rune one.
func DisplayWidth(s string) int {
	n := 0
	for _, r := range s {
		n++
		if wideRune(r) {
			n++
		}
	}
	return n
}

// wideRune reports the East Asian Wide and Fullwidth ranges that cover the
// CJK text and punctuation of the catalogs.
func wideRune(r rune) bool {
	switch {
	case 0x2E80 <= r && r <= 0x303E, // CJK radicals, Kangxi, symbols and punctuation
		0x3041 <= r && r <= 0x33FF, // kana, CJK compatibility, enclosed
		0x3400 <= r && r <= 0x4DBF, // ideographs, extension A
		0x4E00 <= r && r <= 0x9FFF, // ideographs
		0xAC00 <= r && r <= 0xD7A3, // Hangul syllables
		0xF900 <= r && r <= 0xFAFF, // compatibility ideographs
		0xFE30 <= r && r <= 0xFE6F, // compatibility forms, small variants
		0xFF00 <= r && r <= 0xFF60, // fullwidth forms
		0xFFE0 <= r && r <= 0xFFE6: // fullwidth signs
		return true
	}
	return false
}
