package geotiff

import "testing"

// A numeric character reference in a metadata value is a code point, written as
// UTF-8, in hex and in decimal. One that is not a Unicode scalar value is U+FFFD.
func TestUnescapeXMLReferences(t *testing.T) {
	for in, want := range map[string]string{
		"&#xFEFF;surveyed":           "\ufeffsurveyed",
		"&#65279;surveyed":           "\ufeffsurveyed",
		"&#x41;&#66;":                "AB",
		"&#xE9;t&#233;":              "été",
		"&#x6771;&#20140;":           "東京",
		"&#x1F30D;&#127757;":         "🌍🌍",
		"&#x10FFFF;&#1114111;":       "\U0010FFFF\U0010FFFF",
		"&#xD800;|&#57343;":          "\ufffd|\ufffd",
		"&#x110000;|&#1114112;":      "\ufffd|\ufffd",
		"&#xFFFFFFFF;|&#9999999999;": "\ufffd|\ufffd",
		"&lt;&gt;&amp;&apos;&quot;":  `<>&'"`,
	} {
		if got := unescapeXML(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
