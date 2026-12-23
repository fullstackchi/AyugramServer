package wire

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"
)

const fixtures = "../docs/protocol-fixtures/"

func readJSON(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		t.Fatal(name, err)
	}
}

// Case 1.
func TestLinks(t *testing.T) {
	var f struct {
		Valid []struct {
			Link     string
			Host     string
			Port     int
			PinHex   string `json:"pin_hex"`
			TokenHex string `json:"token_hex"`
		}
		Invalid []struct{ Link, Why string }
	}
	readJSON(t, fixtures+"links.json", &f)
	if len(f.Valid) == 0 || len(f.Invalid) == 0 {
		t.Fatal("empty fixture")
	}
	for _, c := range f.Valid {
		l, err := ParseLink(c.Link)
		if err != nil || l.Host != c.Host || l.Port != c.Port || hex.EncodeToString(l.Pin[:]) != c.PinHex || hex.EncodeToString(l.Token[:]) != c.TokenHex {
			t.Errorf("%q: %+v %v", c.Link, l, err)
		}
		if again, err := NewLink(l.Host, l.Port, l.Pin, l.Token); err != nil || again != l {
			t.Errorf("%q: round trip %+v %v", c.Link, again, err)
		}
	}
	for _, c := range f.Invalid {
		if _, err := ParseLink(c.Link); err == nil {
			t.Errorf("accepted: %s", c.Why)
		}
	}
	for _, host := range []string{"", "a b", "a/b", "300.1.1.1", "1.2.3", "fe80::1%eth0", "-a.example", "x@y", strings.Repeat("a", 64)} {
		if _, err := NewLink(host, 1, [32]byte{}, [32]byte{}); err == nil {
			t.Errorf("accepted host %q", host)
		}
	}
}

// Case 29, and proof that our types lose no field of any fixture.
func TestFixturesRoundTrip(t *testing.T) {
	files, _ := filepath.Glob(fixtures + "events-*.json")
	if len(files) < 10 {
		t.Fatal("fixtures not found")
	}
	for _, name := range files {
		// The server cannot send the viewers of stories yet.
		if strings.Contains(name, "unknown-types") || strings.Contains(name, "story-viewers") {
			continue
		}
		var page struct{ Events []json.RawMessage }
		readJSON(t, name, &page)
		for _, raw := range page.Events {
			var e Event
			var want, got any
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatal(name, err)
			}
			out, _ := json.Marshal(e)
			json.Unmarshal(raw, &want)
			json.Unmarshal(out, &got)
			if !reflect.DeepEqual(want, got) {
				t.Errorf("%s: %s", name, out)
			}
		}
	}
	var page struct{ Events []Event }
	readJSON(t, fixtures+"events-text-entities.json", &page)
	m := page.Events[0].Message
	units := utf16.Encode([]rune(m.Text))
	want := []string{"Hello", "world", "example.com", "the docs", "@bob_sample", `print("hi")`, "A quoted line"}
	for i, e := range m.Entities {
		if got := string(utf16.Decode(units[e.Offset : e.Offset+e.Length])); got != want[i] {
			t.Errorf("%s covers %q, want %q", e.Type, got, want[i])
		}
	}
}

func TestBot(t *testing.T) {
	var page struct{ Events []Event }
	readJSON(t, fixtures+"events-sticker.json", &page)
	if m := page.Events[0].Message; m.ViaBot == nil || !m.ViaBot.Bot || m.Chat.Bot {
		t.Errorf("%+v", m)
	}
}

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"a🙂b":                      "a🙂b",
		"a\xed\xa0\xbdb":           "a\ufffdb",
		"\xed\xa0\xbd\xed\xb8\x80": "\ufffd\ufffd",
		"x\xffy":                   "x\ufffdy",
		"\xed\xa0":                 "\ufffd\ufffd",
		"ok\ufffd":                 "ok\ufffd",
	} {
		if got := CleanText(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := CutText("ab🙂c", 3); got != "ab" {
		t.Errorf("cut inside a pair: %q", got)
	}
	if got := CutText("ab🙂c", 4); got != "ab🙂" {
		t.Errorf("cut: %q", got)
	}
}
