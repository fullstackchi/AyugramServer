package recorder

import (
	"math"
	"strings"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/thumbnail"
	"github.com/gotd/td/tg"

	"ayugram-server/store"
	"ayugram-server/wire"
)

const (
	maxPreviewBytes = 32 << 10 // these four are from the protocol
	maxPreviewSide  = 320
	maxReplyText    = 200
	maxWaveform     = 100

	unknownType = "application/octet-stream"
)

// converter turns Telegram's messages into those of the protocol.
type converter struct {
	self   int64
	limits *Limits
	peer   func(wire.Peer) (store.Peer, error) // fills in what is known
	// known returns a stored message, or nil.
	known func(chat wire.Peer, id int) (*wire.Message, error)

	sources []store.Source // files to download
	err     error          // the first error of peer or known
}

func barePeer(p tg.PeerClass) wire.Peer {
	switch p := p.(type) {
	case *tg.PeerUser:
		return wire.Peer{Type: wire.User, ID: p.UserID}
	case *tg.PeerChat:
		return wire.Peer{Type: wire.Group, ID: p.ChatID}
	case *tg.PeerChannel:
		return wire.Peer{Type: wire.Channel, ID: p.ChannelID}
	}
	return wire.Peer{}
}

func (c *converter) full(p wire.Peer) store.Peer {
	v, err := c.peer(p)
	if err != nil && c.err == nil {
		c.err = err
	}
	return v
}

func (c *converter) named(p tg.PeerClass) wire.Peer { return c.full(barePeer(p)).Peer }

func (c *converter) optional(p tg.PeerClass) *wire.Peer {
	if p == nil {
		return nil
	}
	v := c.named(p)
	return &v
}

func (c *converter) message(m *tg.Message) wire.Message {
	chat := c.full(barePeer(m.PeerID))
	out := wire.Message{
		Chat: chat.Peer, ID: m.ID, Date: int64(m.Date), Out: m.Out, Post: m.Post, Silent: m.Silent,
		InvertMedia: m.InvertMedia, EditDate: int64(m.EditDate), PostAuthor: wire.CleanText(m.PostAuthor),
		MediaGroupID: m.GroupedID, Text: wire.CleanText(m.Message), Entities: entities(m.Entities),
	}
	switch from, ok := m.GetFromID(); {
	case ok:
		out.From = c.named(from)
	case chat.Type == wire.User && m.Out:
		out.From = c.named(&tg.PeerUser{UserID: c.self})
	default:
		out.From = chat.Peer
	}
	if id, ok := m.GetViaBotID(); ok {
		out.ViaBot = c.optional(&tg.PeerUser{UserID: id})
		out.ViaBot.Bot = true
	}
	if n, ok := m.GetViews(); ok {
		out.Views = &n
	}
	if chat.Forum {
		out.Topic = &wire.Topic{ID: 1}
	}
	c.reply(&out, m)
	c.forward(&out, m)
	if media, ok := m.GetMedia(); ok {
		out.Media = c.media(&out, media)
	}
	if rich, ok := m.GetRichMessage(); ok {
		c.rich(&out, &rich)
	}
	return out
}

func (c *converter) forward(out *wire.Message, m *tg.Message) {
	f, ok := m.GetFwdFrom()
	if !ok {
		return
	}
	out.Forward = &wire.Forward{
		Date: int64(f.Date), From: c.optional(f.FromID), Name: wire.CleanText(f.FromName),
		MessageID: f.ChannelPost, PostAuthor: wire.CleanText(f.PostAuthor),
	}
	if f.SavedFromPeer != nil && f.SavedFromMsgID != 0 {
		out.Forward.SavedFrom = &wire.SavedFrom{Chat: c.named(f.SavedFromPeer), MessageID: f.SavedFromMsgID}
	}
}

func (c *converter) reply(out *wire.Message, m *tg.Message) {
	r, _ := m.GetReplyTo()
	switch r := r.(type) {
	case *tg.MessageReplyStoryHeader:
		out.Reply = &wire.Reply{Chat: c.optional(r.Peer), StoryID: r.StoryID}
	case *tg.MessageReplyHeader:
		if r.ReplyToScheduled {
			return
		}
		if r.ForumTopic {
			if out.Topic = (&wire.Topic{ID: r.ReplyToTopID}); r.ReplyToTopID == 0 {
				// Not a reply. This is how a message says that it is in a topic.
				if out.Topic.ID = r.ReplyToMsgID; r.QuoteText == "" {
					return
				}
			}
		}
		out.Reply = &wire.Reply{MessageID: r.ReplyToMsgID, Chat: c.optional(r.ReplyToPeerID), TopID: r.ReplyToTopID}
		if from, ok := r.GetReplyFrom(); ok {
			out.Reply.From = c.optional(from.FromID)
		}
		if r.QuoteText != "" {
			out.Reply.Quote = &wire.Quote{Text: wire.CleanText(r.QuoteText), Entities: entities(r.QuoteEntities), Offset: r.QuoteOffset}
		}
		if r.ReplyToMsgID == 0 {
			return
		}
		chat := out.Chat
		if out.Reply.Chat != nil {
			chat = *out.Reply.Chat
		}
		old, err := c.known(chat, r.ReplyToMsgID)
		if err != nil && c.err == nil {
			c.err = err
		}
		if old != nil {
			out.Reply.Text = wire.CutText(old.Text, maxReplyText)
			if out.Reply.From == nil {
				out.Reply.From = &old.From
			}
		}
	}
}

func entities(list []tg.MessageEntityClass) []wire.Entity {
	var out []wire.Entity
	for _, v := range list {
		e := wire.Entity{Offset: v.GetOffset(), Length: v.GetLength()}
		switch v := v.(type) {
		case *tg.MessageEntityBold:
			e.Type = "bold"
		case *tg.MessageEntityItalic:
			e.Type = "italic"
		case *tg.MessageEntityUnderline:
			e.Type = "underline"
		case *tg.MessageEntityStrike:
			e.Type = "strikethrough"
		case *tg.MessageEntitySpoiler:
			e.Type = "spoiler"
		case *tg.MessageEntityCode:
			e.Type = "code"
		case *tg.MessageEntityMention:
			e.Type = "mention"
		case *tg.MessageEntityHashtag:
			e.Type = "hashtag"
		case *tg.MessageEntityCashtag:
			e.Type = "cashtag"
		case *tg.MessageEntityBotCommand:
			e.Type = "bot_command"
		case *tg.MessageEntityURL:
			e.Type = "url"
		case *tg.MessageEntityEmail:
			e.Type = "email"
		case *tg.MessageEntityPhone:
			e.Type = "phone"
		case *tg.MessageEntityBankCard:
			e.Type = "bank_card"
		case *tg.MessageEntityTonAddress:
			e.Type = "ton_address"
		case *tg.MessageEntityPre:
			e.Type, e.Language = "pre", v.Language
		case *tg.MessageEntityBlockquote:
			e.Type, e.Collapsed = "blockquote", v.Collapsed
		case *tg.MessageEntityTextURL:
			e.Type, e.URL = "text_link", v.URL
		case *tg.MessageEntityMentionName:
			e.Type, e.UserID = "text_mention", v.UserID
		case *tg.MessageEntityCustomEmoji:
			e.Type, e.EmojiID = "custom_emoji", v.DocumentID
		case *tg.MessageEntityFormattedDate:
			e.Type, e.Date = "formatted_date", int64(v.Date)
			e.Format = dateFormat(v.Relative, v.ShortTime, v.LongTime, v.ShortDate, v.LongDate, v.DayOfWeek)
		default:
			continue
		}
		out = append(out, e)
	}
	return out
}

func dateFormat(flags ...bool) (out []string) {
	for i, name := range []string{"relative", "short_time", "long_time", "short_date", "long_date", "day_of_week"} {
		if flags[i] {
			out = append(out, name)
		}
	}
	return out
}

func (c *converter) media(m *wire.Message, media tg.MessageMediaClass) *wire.Media {
	switch v := media.(type) {
	case *tg.MessageMediaEmpty:
		return nil
	case *tg.MessageMediaPhoto:
		out := c.photo(m, v.Photo, v.TTLSeconds)
		out.Spoiler = v.Spoiler
		return out
	case *tg.MessageMediaDocument:
		out := c.document(m, v.Document, v.TTLSeconds)
		out.Spoiler = v.Spoiler
		if out.ID == 0 { // destroyed, only the flags are left
			switch {
			case v.Round:
				out.Type = "video_note"
			case v.Voice:
				out.Type = "voice"
			case v.Video:
				out.Type = "video"
			}
		}
		return out
	case *tg.MessageMediaWebPage:
		switch p := v.Webpage.(type) {
		case *tg.WebPage:
			out := &wire.Media{Type: "web_page", URL: p.URL, SiteName: wire.CleanText(p.SiteName), Title: wire.CleanText(p.Title), Description: wire.CleanText(p.Description)}
			if photo, ok := p.Photo.(*tg.Photo); ok {
				out.Preview = preview(photo.Sizes)
			}
			return out
		case *tg.WebPagePending:
			if p.URL != "" {
				return &wire.Media{Type: "web_page", URL: p.URL}
			}
		case *tg.WebPageEmpty:
			if p.URL != "" {
				return &wire.Media{Type: "web_page", URL: p.URL}
			}
		}
		return nil
	case *tg.MessageMediaGeo:
		if out := location(v.Geo); out != nil {
			return out
		}
	case *tg.MessageMediaGeoLive:
		if out := location(v.Geo); out != nil {
			out.Live = true
			return out
		}
	case *tg.MessageMediaVenue:
		if out := location(v.Geo); out != nil {
			out.Title, out.Address = wire.CleanText(v.Title), wire.CleanText(v.Address)
			return out
		}
	case *tg.MessageMediaContact:
		first := wire.CleanText(v.FirstName)
		return &wire.Media{Type: "contact", Phone: &v.PhoneNumber, FirstName: &first, LastName: wire.CleanText(v.LastName), UserID: v.UserID}
	case *tg.MessageMediaPoll:
		out := &wire.Media{Type: "poll", Question: wire.CleanText(v.Poll.Question.Text), Closed: v.Poll.Closed, Multiple: v.Poll.MultipleChoice, Quiz: v.Poll.Quiz}
		for _, a := range v.Poll.Answers {
			if a, ok := a.(*tg.PollAnswer); ok {
				out.Options = append(out.Options, wire.CleanText(a.Text.Text))
			}
		}
		return out
	case *tg.MessageMediaDice:
		return &wire.Media{Type: "dice", Emoji: v.Emoticon, Value: &v.Value}
	case *tg.MessageMediaStory:
		return &wire.Media{Type: "story", Chat: c.optional(v.Peer), StoryID: v.ID}
	case *tg.MessageMediaPaidMedia:
		// A single bought file is an ordinary one. The protocol has no type for
		// several.
		if len(v.ExtendedMedia) == 1 {
			if bought, ok := v.ExtendedMedia[0].(*tg.MessageExtendedMedia); ok {
				return c.media(m, bought.Media)
			}
		}
	}
	name := "unknown"
	if t, ok := media.(interface{ TypeName() string }); ok {
		name = strings.ToLower(strings.TrimPrefix(t.TypeName(), "messageMedia"))
	}
	return &wire.Media{Type: "unsupported", Name: name}
}

func location(p tg.GeoPointClass) *wire.Media {
	g, ok := p.(*tg.GeoPoint)
	if !ok || math.IsNaN(g.Lat+g.Long) || math.IsInf(g.Lat+g.Long, 0) {
		return nil
	}
	return &wire.Media{Type: "location", Latitude: &g.Lat, Longitude: &g.Long}
}

// file describes a file and queues its download, or says why there is none.
func (c *converter) file(m *wire.Message, out *wire.Media, size int64, dc int, loc tg.InputFileLocationClass) {
	limit := c.limits.File
	if m.Post { // only broadcast channels have posts
		limit = c.limits.BroadcastFile
	}
	if size > 0 {
		out.File.Size = &size
	}
	if size > limit {
		out.File.Status, out.File.Reason = wire.Unavailable, wire.ReasonTooLarge
		return
	}
	var b bin.Buffer
	if err := loc.Encode(&b); err != nil || out.ID == 0 {
		out.File.Status, out.File.Reason = wire.Unavailable, wire.ReasonFailed
		return
	}
	c.sources = append(c.sources, store.Source{
		Media: store.MediaKey(out), Chat: m.Chat, MsgID: m.ID, Urgent: out.TTLSeconds != 0, Size: size, DC: dc, Location: b.Buf,
	})
}

func expired(typ, mime string, ttl int) *wire.Media {
	return &wire.Media{Type: typ, TTLSeconds: ttl, File: &wire.File{Status: wire.Unavailable, Reason: wire.ReasonExpired, MimeType: mime}}
}

func (c *converter) photo(m *wire.Message, photo tg.PhotoClass, ttl int) *wire.Media {
	p, ok := photo.(*tg.Photo)
	if !ok {
		return expired("photo", "image/jpeg", ttl)
	}
	out := &wire.Media{Type: "photo", ID: p.ID, TTLSeconds: ttl, Preview: preview(p.Sizes), File: &wire.File{MimeType: "image/jpeg"}}
	var w, h, size int
	var typ string
	for _, s := range p.Sizes {
		var sw, sh, bytes int
		var st string
		switch s := s.(type) {
		case *tg.PhotoSize:
			sw, sh, bytes, st = s.W, s.H, s.Size, s.Type
		case *tg.PhotoCachedSize:
			sw, sh, bytes, st = s.W, s.H, len(s.Bytes), s.Type
		case *tg.PhotoSizeProgressive:
			sw, sh, st = s.W, s.H, s.Type
			for _, n := range s.Sizes {
				bytes = max(bytes, n)
			}
		}
		if sw*sh > w*h {
			w, h, size, typ = sw, sh, bytes, st
		}
	}
	out.Width, out.Height = &w, &h
	if typ == "" {
		out.File.Status, out.File.Reason = wire.Unavailable, wire.ReasonFailed
		return out
	}
	c.file(m, out, int64(size), p.DCID, &tg.InputPhotoFileLocation{ID: p.ID, AccessHash: p.AccessHash, FileReference: p.FileReference, ThumbSize: typ})
	return out
}

func (c *converter) document(m *wire.Message, document tg.DocumentClass, ttl int) *wire.Media {
	d, ok := document.(*tg.Document)
	if !ok {
		return expired("document", unknownType, ttl)
	}
	out := &wire.Media{Type: "document", ID: d.ID, TTLSeconds: ttl, Preview: preview(d.Thumbs), File: &wire.File{MimeType: d.MimeType}}
	if out.File.MimeType == "" {
		out.File.MimeType = unknownType
	}
	var sticker, animated bool
	for _, a := range d.Attributes {
		switch a := a.(type) {
		case *tg.DocumentAttributeFilename:
			out.File.Name = wire.CleanText(a.FileName)
		case *tg.DocumentAttributeImageSize:
			out.Width, out.Height = &a.W, &a.H
		case *tg.DocumentAttributeAnimated:
			animated = true
		case *tg.DocumentAttributeSticker:
			sticker = true
			out.Emoji = a.Alt
			if set, ok := a.Stickerset.(*tg.InputStickerSetShortName); ok {
				out.SetName = set.ShortName
			}
		case *tg.DocumentAttributeVideo:
			out.Type = "video"
			if a.RoundMessage {
				out.Type = "video_note"
			}
			out.Width, out.Height = &a.W, &a.H
			if !math.IsNaN(a.Duration) && !math.IsInf(a.Duration, 0) {
				out.Duration = &a.Duration
			}
		case *tg.DocumentAttributeAudio:
			seconds := float64(a.Duration)
			out.Type, out.Duration = "audio", &seconds
			if a.Voice {
				out.Type, out.Waveform = "voice", waveform(a.Waveform)
			}
			out.Title, out.Performer = wire.CleanText(a.Title), wire.CleanText(a.Performer)
		}
	}
	switch {
	case sticker:
		out.Type, out.Duration = "sticker", nil
	case animated:
		out.Type = "animation"
	}
	c.file(m, out, d.Size, d.DCID, &tg.InputDocumentFileLocation{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference})
	return out
}

// waveform unpacks numbers of 5 bits, the lowest bits first.
func waveform(b []byte) []int {
	var out []int
	for bit := 0; bit+5 <= len(b)*8 && len(out) < maxWaveform; bit += 5 {
		v := int(b[bit/8]) >> (bit % 8)
		if bit%8 > 3 {
			v |= int(b[bit/8+1]) << (8 - bit%8)
		}
		out = append(out, v&31)
	}
	return out
}

// preview returns the best image that came with the message itself.
func preview(sizes []tg.PhotoSizeClass) *wire.Preview {
	var out *wire.Preview
	for _, s := range sizes {
		switch s := s.(type) {
		case *tg.PhotoCachedSize:
			if len(s.Bytes) == 0 || len(s.Bytes) > maxPreviewBytes || s.W > maxPreviewSide || s.H > maxPreviewSide {
				continue
			}
			if mime := imageType(s.Bytes); mime != "" {
				return &wire.Preview{MimeType: mime, Width: s.W, Height: s.H, Data: s.Bytes}
			}
		case *tg.PhotoStrippedSize:
			if jpeg, err := thumbnail.Expand(s.Bytes); err == nil {
				out = &wire.Preview{MimeType: "image/jpeg", Width: int(s.Bytes[2]), Height: int(s.Bytes[1]), Data: jpeg}
			}
		}
	}
	return out
}

func imageType(b []byte) string {
	switch s := string(b); {
	case strings.HasPrefix(s, "\xff\xd8\xff"):
		return "image/jpeg"
	case strings.HasPrefix(s, "\x89PNG"):
		return "image/png"
	case strings.HasPrefix(s, "RIFF") && len(s) > 12 && s[8:12] == "WEBP":
		return "image/webp"
	}
	return ""
}
