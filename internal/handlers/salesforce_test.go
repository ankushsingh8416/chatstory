package handlers

import "testing"

func TestIndianMobileRe(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"my number is 9876543210", "9876543210"},
		{"+91 9876543210 call me", "9876543210"},
		{"919876543210", "9876543210"},
		{"budget 10 Cr. - 15 Cr.", ""},
		{"Estate 361, Gurugram", ""},
	}
	for _, c := range cases {
		m := indianMobileRe.FindStringSubmatch(c.text)
		got := ""
		if m != nil {
			got = m[1]
		}
		if got != c.want {
			t.Errorf("indianMobileRe(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestNormalizeProjectName(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"Estate 105, Noida", "Estate105"},
		{"Estate 360, Gurugram", "Estate 360"},
		{"Estate 361, Gurugram", "Estate 361 Residences"},
		{"The Terraces, Gurugram", "Estate 361 - The Terraces"},
		{"Max District", "Max District"},
		{"Max Square Two", "Max Square - Two"},
		{"The Bungalows", "The Bungalows"},
		{"222 Rajpur, Dehradun", "222 Rajpur"},
		{"Max One (Office)", "MAX One"},
		{"", ""},
		{"Some Unknown Project, City", "Some Unknown Project"},
	}
	for _, c := range cases {
		if got := normalizeProjectName(c.raw); got != c.want {
			t.Errorf("normalizeProjectName(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestPickBotPersonaName(t *testing.T) {
	allowed := make(map[string]bool, len(botPersonaNames))
	for _, n := range botPersonaNames {
		allowed[n] = true
	}
	for i := 0; i < 50; i++ {
		got := pickBotPersonaName()
		if !allowed[got] {
			t.Errorf("pickBotPersonaName() = %q, not in botPersonaNames", got)
		}
	}
}

func TestLooksLikeQuestion(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"Does Max Estates sell commercial buildings?", true},
		{"Does Max Estates sell commercial buildings", true}, // "Does" opener, no "?"
		{"What is the price of Estate 128", true},
		{"show me commercial options", false},
		{"Commercial", false},
		{"I want to see residential projects", false},
		{"", false},
	}
	for _, c := range cases {
		if got := looksLikeQuestion(c.text); got != c.want {
			t.Errorf("looksLikeQuestion(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

func TestLeadNameRe(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"my name is Rahul, 9876543210", "Rahul"},
		{"I'm Rahul Sharma", "Rahul Sharma"},
		{"9876543210", ""},
	}
	for _, c := range cases {
		got := ""
		if m := leadNameRe.FindStringSubmatch(c.text); m != nil {
			got = m[1]
		}
		if got != c.want {
			t.Errorf("leadNameRe(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

// TestExtractBareName covers the fallback used when a user answers a flow's
// "share your name and phone number" prompt with nothing but those two
// things (no "my name is" phrasing for leadNameRe to match).
func TestExtractBareName(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"Ankush\n9801516770", "Ankush"},
		{"Ankush, 9801516770", "Ankush"},
		{"Ankush Sharma - 9801516770", "Ankush Sharma"},
		{"9801516770 Ankush", "Ankush"},
		{"Rahul Kumar\n+91 9801516770", "Rahul Kumar"},
		{"call me at 9801516770 for estate 105 pricing please", ""},
		{"9801516770", ""},
	}
	for _, c := range cases {
		if got := extractBareName(c.text); got != c.want {
			t.Errorf("extractBareName(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}
