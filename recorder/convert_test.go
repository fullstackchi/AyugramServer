package recorder

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"ayugram-server/store"
	"ayugram-server/wire"
)

func testConverter(limits Limits) *converter {
	return &converter{
		self: 1000, limits: &limits,
		peer: func(p wire.Peer) (store.Peer, error) {
			names := map[int64]string{alice: "Alice", 1000: "Me", 300: "Forum"}
			p.Name = names[p.ID]
			return store.Peer{Peer: p, Forum: p.ID == 300}, nil
		},
		known: func(chat wire.Peer, id int) (*wire.Message, error) {
			if id == 5 {
				return &wire.Message{Text: strings.Repeat("ä", 500), From: wire.Peer{Type: wire.User, ID: 7}}, nil
			}
			return nil, nil
		},
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestConvertMedia(t *testing.T) {
	document := func(size int64, a ...tg.DocumentAttributeClass) *tg.MessageMediaDocument {
		m := &tg.MessageMediaDocument{}
		m.SetDocument(&tg.Document{ID: 9, MimeType: "x/y", Size: size, Attributes: a})
		return m
	}
	video := &tg.DocumentAttributeVideo{Duration: 1.5, W: 3, H: 4}
	round := *video
	round.RoundMessage = true
	voice := &tg.DocumentAttributeAudio{Voice: true, Duration: 2}
	voice.SetWaveform([]byte{0xff, 0x03})
	destroyed := &tg.MessageMediaDocument{Voice: true}
	destroyed.SetTTLSeconds(math.MaxInt32)
	photoGone := &tg.MessageMediaPhoto{}
	photoGone.SetTTLSeconds(10)
	const file = `"file":{"status":"","size":7,"mime_type":"x/y"}`
	for _, c := range []struct {
		media tg.MessageMediaClass
		want  string
	}{
		{document(7), `{"type":"document","id":"9",` + file + `}`},
		{document(7, video), `{"type":"video","id":"9",` + file + `,"width":3,"height":4,"duration":1.5}`},
		{document(7, video, &tg.DocumentAttributeAnimated{}), `{"type":"animation","id":"9",` + file + `,"width":3,"height":4,"duration":1.5}`},
		{document(7, &round), `{"type":"video_note","id":"9",` + file + `,"width":3,"height":4,"duration":1.5}`},
		{document(7, voice), `{"type":"voice","id":"9",` + file + `,"duration":2,"waveform":[31,31,0]}`},
		{document(7, &tg.DocumentAttributeAudio{Duration: 2, Title: "T", Performer: "P"}), `{"type":"audio","id":"9",` + file + `,"duration":2,"title":"T","performer":"P"}`},
		{document(7, &tg.DocumentAttributeSticker{Alt: "😀", Stickerset: &tg.InputStickerSetShortName{ShortName: "set"}}, video), `{"type":"sticker","id":"9",` + file + `,"width":3,"height":4,"emoji":"😀","set_name":"set"}`},
		{document(101), `{"type":"document","id":"9","file":{"status":"unavailable","size":101,"mime_type":"x/y","reason":"too_large"}}`},
		{destroyed, `{"type":"voice","file":{"status":"unavailable","mime_type":"application/octet-stream","reason":"expired"},"ttl_seconds":2147483647}`},
		{photoGone, `{"type":"photo","file":{"status":"unavailable","mime_type":"image/jpeg","reason":"expired"},"ttl_seconds":10}`},
		{&tg.MessageMediaGeo{Geo: &tg.GeoPoint{Lat: 1, Long: 2}}, `{"type":"location","latitude":1,"longitude":2}`},
		{&tg.MessageMediaGeo{Geo: &tg.GeoPoint{Lat: math.NaN()}}, `{"type":"unsupported","name":"geo"}`},
		{&tg.MessageMediaGeoLive{Geo: &tg.GeoPoint{Lat: 1, Long: 2}}, `{"type":"location","latitude":1,"longitude":2,"live":true}`},
		{&tg.MessageMediaVenue{Geo: &tg.GeoPoint{Lat: 1, Long: 2}, Title: "Cafe", Address: "Street"}, `{"type":"location","title":"Cafe","latitude":1,"longitude":2,"address":"Street"}`},
		{&tg.MessageMediaContact{PhoneNumber: "1", FirstName: "A", UserID: 5}, `{"type":"contact","phone":"1","first_name":"A","user_id":"5"}`},
		{&tg.MessageMediaPoll{Poll: tg.Poll{Quiz: true, Question: tg.TextWithEntities{Text: "Q"}, Answers: []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "a"}}}}}, `{"type":"poll","question":"Q","options":["a"],"quiz":true}`},
		{&tg.MessageMediaDice{Emoticon: "🎲", Value: 6}, `{"type":"dice","emoji":"🎲","value":6}`},
		{&tg.MessageMediaWebPage{Webpage: &tg.WebPage{URL: "u", Title: "t"}}, `{"type":"web_page","title":"t","url":"u"}`},
		{&tg.MessageMediaWebPage{Webpage: &tg.WebPageEmpty{}}, `null`},
		{&tg.MessageMediaStory{Peer: &tg.PeerUser{UserID: alice}, ID: 3}, `{"type":"story","chat":{"type":"user","id":"555","name":"Alice"},"story_id":3}`},
		{&tg.MessageMediaGame{}, `{"type":"unsupported","name":"game"}`},
		{&tg.MessageMediaPaidMedia{ExtendedMedia: []tg.MessageExtendedMediaClass{&tg.MessageExtendedMedia{Media: document(7)}}}, `{"type":"document","id":"9",` + file + `}`},
	} {
		c0 := testConverter(Limits{File: 100, BroadcastFile: 50})
		m := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: alice}}
		m.SetMedia(c.media)
		got := c0.message(m)
		if s := asJSON(t, got.Media); s != c.want {
			t.Errorf("%T:\n%s instead of\n%s", c.media, s, c.want)
		}
		if queued := strings.Contains(c.want, `"status":""`); queued != (len(c0.sources) == 1) {
			t.Errorf("%T: %d downloads", c.media, len(c0.sources))
		}
	}

	// A file between the two limits: kept in a supergroup, not in a broadcast.
	for _, post := range []bool{false, true} {
		c := testConverter(Limits{File: 100, BroadcastFile: 50})
		m := &tg.Message{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 1}, Post: post}
		m.SetMedia(document(70))
		if c.message(m); len(c.sources) != map[bool]int{false: 1, true: 0}[post] {
			t.Errorf("post %v: %d downloads", post, len(c.sources))
		}
	}
}

func TestConvertMessage(t *testing.T) {
	c := testConverter(DefaultLimits())
	reply := func(h *tg.MessageReplyHeader) *tg.Message {
		m := &tg.Message{ID: 9, PeerID: &tg.PeerChannel{ChannelID: 300}}
		m.SetFromID(&tg.PeerUser{UserID: alice})
		m.SetReplyTo(h)
		return m
	}
	// In the general topic, in a topic, a reply in a topic.
	if m := c.message(&tg.Message{ID: 9, PeerID: &tg.PeerChannel{ChannelID: 300}}); m.Topic == nil || m.Topic.ID != 1 || m.From.ID != 300 {
		t.Error(asJSON(t, m))
	}
	if m := c.message(reply(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 44})); m.Topic.ID != 44 || m.Reply != nil {
		t.Error(asJSON(t, m))
	}
	m := c.message(reply(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 5, ReplyToTopID: 44, QuoteText: "q", Quote: true}))
	if m.Topic.ID != 44 || m.Reply.MessageID != 5 || m.Reply.Quote.Text != "q" || m.Reply.From.ID != 7 || len([]rune(m.Reply.Text)) > maxReplyText+1 || !strings.HasPrefix(m.Reply.Text, "ää") {
		t.Error(asJSON(t, m))
	}

	// Who sent it, where Telegram leaves it out.
	private := func(out bool) *tg.Message {
		return &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: alice}, Out: out}
	}
	if a, b := c.message(private(false)), c.message(private(true)); a.From.ID != alice || b.From.ID != 1000 || b.Chat.ID != alice || !b.Out {
		t.Error(asJSON(t, a), asJSON(t, b))
	}
	forwarded := private(false)
	head := tg.MessageFwdHeader{Date: 5, ChannelPost: 6}
	head.SetFromID(&tg.PeerChannel{ChannelID: 300})
	forwarded.SetFwdFrom(head)
	if m := c.message(forwarded); m.Forward.From.Name != "Forum" || m.Forward.MessageID != 6 {
		t.Error(asJSON(t, m))
	}
}

func TestRichText(t *testing.T) {
	c := testConverter(DefaultLimits())
	plain := func(s string) tg.RichTextClass { return &tg.TextPlain{Text: s} }
	m := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: alice}}
	m.SetRichMessage(tg.RichMessage{
		Blocks: []tg.PageBlockClass{
			&tg.PageBlockHeading1{Text: plain("😀 Title")},
			&tg.PageBlockParagraph{Text: &tg.TextConcat{Texts: []tg.RichTextClass{plain("see "), &tg.TextURL{Text: &tg.TextBold{Text: plain("this")}, URL: "https://x"}}}},
			&tg.PageBlockDocument{DocumentID: 9},
			&tg.PageBlockOrderedList{Items: []tg.PageListOrderedItemClass{&tg.PageListOrderedItemText{Text: plain("one")}, &tg.PageListOrderedItemText{Text: plain("two")}}},
		},
		Documents: []tg.DocumentClass{&tg.Document{ID: 8, Size: 1}, &tg.Document{ID: 9, Size: 1}},
	})
	got := c.message(m)
	if got.Text != "😀 Title\nsee this\n1. one\n2. two" || !got.Rich {
		t.Errorf("%q", got.Text)
	}
	if s := asJSON(t, got.Entities); s != `[{"type":"bold","offset":0,"length":8},{"type":"text_link","offset":13,"length":4,"url":"https://x"},{"type":"bold","offset":13,"length":4}]` {
		t.Error(s)
	}
	if len(got.Attachments) != 2 || got.Attachments[0].ID != 9 || len(c.sources) != 2 {
		t.Error(asJSON(t, got.Attachments))
	}
}

// Anybody can send the account anything. No message may stop the server or
// produce something that the protocol cannot express.
func TestConvertAnything(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	create := tg.TypesConstructorMap()
	var all []reflect.Value
	for _, f := range create {
		all = append(all, reflect.ValueOf(f()))
	}
	fits := map[reflect.Type][]reflect.Type{}
	implementers := func(i reflect.Type) []reflect.Type {
		if _, ok := fits[i]; !ok {
			fits[i] = []reflect.Type{}
			for _, v := range all {
				if v.Type().Implements(i) {
					fits[i] = append(fits[i], v.Type().Elem())
				}
			}
		}
		return fits[i]
	}
	var fill func(v reflect.Value, depth int)
	fill = func(v reflect.Value, depth int) {
		switch v.Kind() {
		case reflect.Bool:
			v.SetBool(r.IntN(2) == 0)
		case reflect.Int, reflect.Int32, reflect.Int64:
			v.SetInt([]int64{0, 1, 5, 300, 70000, -1, math.MaxInt32}[r.IntN(7)])
		case reflect.Float64:
			v.SetFloat([]float64{0, 1.5, math.NaN(), math.Inf(1)}[r.IntN(4)])
		case reflect.String:
			v.SetString([]string{"", "text", "\xff\xfe", "😀\x00", "x/y"}[r.IntN(5)])
		case reflect.Uint32: // Flags: every optional field is present
			v.SetUint(uint64(r.Uint32() | r.Uint32()))
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Field(i).CanSet() {
					fill(v.Field(i), depth)
				}
			}
		case reflect.Slice:
			n := r.IntN(4)
			if depth > 6 {
				n = 0
			}
			v.Set(reflect.MakeSlice(v.Type(), n, n))
			for i := range n {
				if v.Type().Elem().Kind() == reflect.Uint8 {
					v.Index(i).SetUint(uint64(r.IntN(256)))
				} else {
					fill(v.Index(i), depth+1)
				}
			}
		case reflect.Interface:
			list := implementers(v.Type())
			if len(list) == 0 || r.IntN(30) == 0 {
				return // nil: a missing optional field, or not encodable
			}
			p := reflect.New(list[r.IntN(len(list))])
			for try := 0; depth > 5 && try < 50 && p.Elem().NumField() > 2; try++ { // simple ones
				p = reflect.New(list[r.IntN(len(list))])
			}
			fill(p.Elem(), depth+1)
			v.Set(p)
		}
	}
	kinds := map[string]int{}
	tried := 0
	for range 60000 {
		random := &tg.Message{}
		fill(reflect.ValueOf(random).Elem(), 0)
		random.PeerID = &tg.PeerUser{UserID: alice}
		// Only what can really arrive.
		var b bin.Buffer
		m := &tg.Message{}
		if random.Encode(&b) != nil || m.Decode(&b) != nil {
			continue
		}
		tried++
		c := testConverter(DefaultLimits())
		got := c.message(m)
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("%v: %+v", err, m)
		}
		if got.Media != nil {
			kinds[got.Media.Type]++
		}
		units := utf16Len(got.Text)
		if got.Rich {
			kinds["rich"]++
			for _, e := range got.Entities {
				if e.Offset < 0 || e.Length <= 0 || e.Offset+e.Length > units {
					t.Fatalf("entity outside of the text: %+v, %d units", e, units)
				}
			}
		}
		var again wire.Message
		if err := json.Unmarshal(raw, &again); err != nil || again.Text != got.Text {
			t.Fatalf("%v: %s", err, raw)
		}
		for _, s := range c.sources {
			if s.Media == "" {
				t.Fatal("a download without a key")
			}
			if _, err := tg.DecodeInputFileLocation(&bin.Buffer{Buf: s.Location}); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Log(tried, kinds)
	if len(kinds) < 14 || tried < 5000 {
		t.Errorf("only %d messages were tried, with these kinds: %v", tried, kinds)
	}
}
