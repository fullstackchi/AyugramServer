// Package wire holds the types of docs/PROTOCOL.md.
package wire

const (
	Deleted = "deleted"
	Edited  = "edited"
	Viewed  = "story_viewers"

	Available   = "available"
	Unavailable = "unavailable"

	ReasonExpired  = "expired"
	ReasonTooLarge = "too_large"
	ReasonNotKept  = "not_kept"
	ReasonFailed   = "failed"
)

type Event struct {
	Seq        int64    `json:"seq"`
	EventID    string   `json:"event_id"`
	Type       string   `json:"type"`
	DeletedAt  int64    `json:"deleted_at,omitempty"`
	ReplacedAt int64    `json:"replaced_at,omitempty"`
	Message    *Message `json:"message,omitempty"`
	StoryID    int      `json:"story_id,omitempty"`
	Viewers    []Viewer `json:"viewers,omitempty"`
}

// Viewer is a person who viewed a story of the account.
type Viewer struct {
	User     Peer      `json:"user"`
	Date     int64     `json:"date"`
	Reaction *Reaction `json:"reaction,omitempty"`
}

type Reaction struct {
	Type    string `json:"type"` // emoji or custom_emoji
	Emoji   string `json:"emoji,omitempty"`
	EmojiID int64  `json:"emoji_id,omitempty,string"`
}

const (
	User    = "user"
	Group   = "group"
	Channel = "channel"
)

type Peer struct {
	Type     string `json:"type"`
	ID       int64  `json:"id,string"`
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
}

type Message struct {
	Chat         Peer     `json:"chat"`
	ID           int      `json:"id"`
	Date         int64    `json:"date"`
	From         Peer     `json:"from"`
	Out          bool     `json:"out,omitempty"`
	Post         bool     `json:"post,omitempty"`
	Silent       bool     `json:"silent,omitempty"`
	InvertMedia  bool     `json:"invert_media,omitempty"`
	EditDate     int64    `json:"edit_date"`
	LastEditDate int64    `json:"last_edit_date"`
	PostAuthor   string   `json:"post_author,omitempty"`
	ViaBot       *Peer    `json:"via_bot,omitempty"`
	Views        *int     `json:"views,omitempty"`
	MediaGroupID int64    `json:"media_group_id,omitempty,string"`
	Topic        *Topic   `json:"topic,omitempty"`
	Forward      *Forward `json:"forward,omitempty"`
	Reply        *Reply   `json:"reply,omitempty"`
	Text         string   `json:"text,omitempty"`
	Entities     []Entity `json:"entities,omitempty"`
	Rich         bool     `json:"rich,omitempty"`
	Media        *Media   `json:"media,omitempty"`
	Attachments  []*Media `json:"attachments,omitempty"`
}

// Files returns every media object that has a file.
func (m *Message) Files() []*Media {
	var out []*Media
	if m.Media != nil && m.Media.File != nil {
		out = append(out, m.Media)
	}
	for _, a := range m.Attachments {
		if a.File != nil {
			out = append(out, a)
		}
	}
	return out
}

type Topic struct {
	ID    int    `json:"id"`
	Title string `json:"title,omitempty"`
}

type Forward struct {
	Date       int64      `json:"date"`
	From       *Peer      `json:"from,omitempty"`
	Name       string     `json:"name,omitempty"`
	MessageID  int        `json:"message_id,omitempty"`
	PostAuthor string     `json:"post_author,omitempty"`
	SavedFrom  *SavedFrom `json:"saved_from,omitempty"`
}

type SavedFrom struct {
	Chat      Peer `json:"chat"`
	MessageID int  `json:"message_id"`
}

type Reply struct {
	MessageID int    `json:"message_id,omitempty"`
	Chat      *Peer  `json:"chat,omitempty"`
	TopID     int    `json:"top_id,omitempty"`
	StoryID   int    `json:"story_id,omitempty"`
	From      *Peer  `json:"from,omitempty"`
	Text      string `json:"text,omitempty"`
	Quote     *Quote `json:"quote,omitempty"`
}

type Quote struct {
	Text     string   `json:"text"`
	Entities []Entity `json:"entities,omitempty"`
	Offset   int      `json:"offset"`
}

type Entity struct {
	Type      string   `json:"type"`
	Offset    int      `json:"offset"`
	Length    int      `json:"length"`
	Language  string   `json:"language,omitempty"`
	Collapsed bool     `json:"collapsed,omitempty"`
	URL       string   `json:"url,omitempty"`
	UserID    int64    `json:"user_id,omitempty,string"`
	EmojiID   int64    `json:"emoji_id,omitempty,string"`
	Date      int64    `json:"date,omitempty"`
	Format    []string `json:"format,omitempty"`
}

type Media struct {
	Type       string   `json:"type"`
	ID         int64    `json:"id,omitempty,string"`
	File       *File    `json:"file,omitempty"`
	Preview    *Preview `json:"preview,omitempty"`
	Spoiler    bool     `json:"spoiler,omitempty"`
	TTLSeconds int      `json:"ttl_seconds,omitempty"`

	Width    *int     `json:"width,omitempty"`
	Height   *int     `json:"height,omitempty"`
	Duration *float64 `json:"duration,omitempty"`
	Waveform []int    `json:"waveform,omitempty"`

	Title     string `json:"title,omitempty"` // audio, web_page, location
	Performer string `json:"performer,omitempty"`
	Emoji     string `json:"emoji,omitempty"` // sticker, dice
	SetName   string `json:"set_name,omitempty"`

	URL         string `json:"url,omitempty"`
	SiteName    string `json:"site_name,omitempty"`
	Description string `json:"description,omitempty"`

	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
	Live      bool     `json:"live,omitempty"`
	Address   string   `json:"address,omitempty"`

	Phone     *string `json:"phone,omitempty"`
	FirstName *string `json:"first_name,omitempty"`
	LastName  string  `json:"last_name,omitempty"`
	UserID    int64   `json:"user_id,omitempty,string"`

	Question string   `json:"question,omitempty"`
	Options  []string `json:"options,omitempty"`
	Closed   bool     `json:"closed,omitempty"`
	Multiple bool     `json:"multiple,omitempty"`
	Quiz     bool     `json:"quiz,omitempty"`

	Value *int `json:"value,omitempty"`

	Chat    *Peer `json:"chat,omitempty"`
	StoryID int   `json:"story_id,omitempty"`

	Name string `json:"name,omitempty"` // unsupported
}

type File struct {
	Status   string `json:"status"`
	SHA256   string `json:"sha256,omitempty"`
	Size     *int64 `json:"size,omitempty"`
	MimeType string `json:"mime_type"`
	Name     string `json:"name,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type Preview struct {
	MimeType string `json:"mime_type"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Data     []byte `json:"data"`
}
