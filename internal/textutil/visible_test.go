package textutil

import "testing"

func TestVisible(t *testing.T) {
	for in, want := range map[string]string{
		"a := 1\t// plain":       "a := 1\t// plain",
		"héllo 世界 ✔️":            "héllo 世界 ✔️",
		"x\ry":                   `x\ry`,
		"if a \u202e{ return }":  `if a \u{202E}{ return }`,
		"na\u200bme":             `na\u{200B}me`,
		"tag \U000e0041":         `tag \u{E0041}`,
		"bell \x07 and del \x7f": `bell \u{0007} and del \u{007F}`,
	} {
		if got := Visible(in); got != want {
			t.Errorf("Visible(%q) = %q, want %q", in, got, want)
		}
	}
}
