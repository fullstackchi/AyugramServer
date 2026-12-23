package recorder

import (
	"slices"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"

	"ayugram-server/wire"
)

const maxRichText = 100_000 // UTF-16 units, from the protocol

// rich fills in the plain version of a rich message and its files.
func (c *converter) rich(out *wire.Message, r *tg.RichMessage) {
	w := richWriter{}
	w.blocks(r.Blocks)
	out.Rich, out.Entities = true, nil
	out.Text = wire.CutText(w.text.String(), maxRichText)
	n := utf16Len(out.Text)
	for _, e := range w.entities {
		if e.Length = min(e.Length, n-e.Offset); e.Length > 0 {
			out.Entities = append(out.Entities, e)
		}
	}

	files := map[int64]*wire.Media{}
	var rest []int64
	for _, p := range r.Photos {
		if p, ok := p.(*tg.Photo); ok {
			files[p.ID], rest = c.photo(out, p, 0), append(rest, p.ID)
		}
	}
	for _, d := range r.Documents {
		if d, ok := d.(*tg.Document); ok {
			files[d.ID], rest = c.document(out, d, 0), append(rest, d.ID)
		}
	}
	for _, id := range append(w.files, rest...) { // in the order of the text
		if f := files[id]; f != nil {
			out.Attachments = append(out.Attachments, f)
			delete(files, id)
		}
	}
}

func utf16Len(s string) (n int) {
	for _, r := range s {
		if n++; r > 0xFFFF {
			n++
		}
	}
	return n
}

type richWriter struct {
	text     strings.Builder
	n        int // UTF-16 units written
	entities []wire.Entity
	files    []int64
}

func (w *richWriter) write(s string) {
	s = wire.CleanText(s)
	w.text.WriteString(s)
	w.n += utf16Len(s)
}

// line starts a new line, unless the text is at the start of one.
func (w *richWriter) line() {
	if s := w.text.String(); s != "" && !strings.HasSuffix(s, "\n") {
		w.write("\n")
	}
}

// mark writes something and puts an entity around it.
func (w *richWriter) mark(e wire.Entity, write func()) {
	at := len(w.entities)
	e.Offset = w.n
	write()
	if e.Length = w.n - e.Offset; e.Length > 0 {
		w.entities = slices.Insert(w.entities, at, e) // outer ones first
	}
}

func (w *richWriter) rich(t tg.RichTextClass) {
	as := func(typ string, inner tg.RichTextClass) {
		w.mark(wire.Entity{Type: typ}, func() { w.rich(inner) })
	}
	switch t := t.(type) {
	case *tg.TextPlain:
		w.write(t.Text)
	case *tg.TextConcat:
		for _, part := range t.Texts {
			w.rich(part)
		}
	case *tg.TextBold:
		as("bold", t.Text)
	case *tg.TextItalic:
		as("italic", t.Text)
	case *tg.TextUnderline:
		as("underline", t.Text)
	case *tg.TextStrike:
		as("strikethrough", t.Text)
	case *tg.TextFixed:
		as("code", t.Text)
	case *tg.TextSpoiler:
		as("spoiler", t.Text)
	case *tg.TextMention:
		as("mention", t.Text)
	case *tg.TextHashtag:
		as("hashtag", t.Text)
	case *tg.TextCashtag:
		as("cashtag", t.Text)
	case *tg.TextBotCommand:
		as("bot_command", t.Text)
	case *tg.TextAutoURL:
		as("url", t.Text)
	case *tg.TextAutoEmail:
		as("email", t.Text)
	case *tg.TextAutoPhone:
		as("phone", t.Text)
	case *tg.TextBankCard:
		as("bank_card", t.Text)
	case *tg.TextTonAddress:
		as("ton_address", t.Text)
	case *tg.TextURL:
		w.mark(wire.Entity{Type: "text_link", URL: t.URL}, func() { w.rich(t.Text) })
	case *tg.TextEmail:
		w.mark(wire.Entity{Type: "text_link", URL: "mailto:" + t.Email}, func() { w.rich(t.Text) })
	case *tg.TextPhone:
		w.mark(wire.Entity{Type: "text_link", URL: "tel:" + t.Phone}, func() { w.rich(t.Text) })
	case *tg.TextMentionName:
		w.mark(wire.Entity{Type: "text_mention", UserID: t.UserID}, func() { w.rich(t.Text) })
	case *tg.TextCustomEmoji:
		w.mark(wire.Entity{Type: "custom_emoji", EmojiID: t.DocumentID}, func() { w.write(t.Alt) })
	case *tg.TextDate:
		w.mark(wire.Entity{Type: "formatted_date", Date: int64(t.Date),
			Format: dateFormat(t.Relative, t.ShortTime, t.LongTime, t.ShortDate, t.LongDate, t.DayOfWeek)}, func() { w.rich(t.Text) })
	case *tg.TextSubscript:
		w.rich(t.Text)
	case *tg.TextSuperscript:
		w.rich(t.Text)
	case *tg.TextMarked:
		w.rich(t.Text)
	case *tg.TextAnchor:
		w.rich(t.Text)
	case *tg.TextDiff:
		w.rich(t.Text)
	case *tg.TextButton:
		w.rich(t.Text)
	case *tg.TextMath:
		w.write(t.Source)
	case *tg.TextImage:
		w.files = append(w.files, t.DocumentID)
	}
}

func (w *richWriter) blocks(list []tg.PageBlockClass) {
	for _, b := range list {
		w.line()
		w.block(b)
	}
}

func (w *richWriter) caption(p tg.PageCaption) {
	w.line()
	w.rich(p.Text)
	w.line()
	w.rich(p.Credit)
}

func (w *richWriter) block(b tg.PageBlockClass) {
	heading := func(t tg.RichTextClass) { w.mark(wire.Entity{Type: "bold"}, func() { w.rich(t) }) }
	file := func(id int64, caption tg.PageCaption) {
		w.files = append(w.files, id)
		w.caption(caption)
	}
	switch b := b.(type) {
	case *tg.PageBlockTitle:
		heading(b.Text)
	case *tg.PageBlockSubtitle:
		heading(b.Text)
	case *tg.PageBlockHeader:
		heading(b.Text)
	case *tg.PageBlockSubheader:
		heading(b.Text)
	case *tg.PageBlockKicker:
		heading(b.Text)
	case *tg.PageBlockHeading1:
		heading(b.Text)
	case *tg.PageBlockHeading2:
		heading(b.Text)
	case *tg.PageBlockHeading3:
		heading(b.Text)
	case *tg.PageBlockHeading4:
		heading(b.Text)
	case *tg.PageBlockHeading5:
		heading(b.Text)
	case *tg.PageBlockHeading6:
		heading(b.Text)
	case *tg.PageBlockParagraph:
		w.rich(b.Text)
	case *tg.PageBlockFooter:
		w.rich(b.Text)
	case *tg.PageBlockThinking:
		w.rich(b.Text)
	case *tg.PageBlockAuthorDate:
		w.rich(b.Author)
	case *tg.PageBlockPreformatted:
		w.mark(wire.Entity{Type: "pre", Language: b.Language}, func() { w.rich(b.Text) })
	case *tg.PageBlockMath:
		w.write(b.Source)
	case *tg.PageBlockBlockquote:
		w.mark(wire.Entity{Type: "blockquote", Collapsed: b.Collapsed}, func() { w.rich(b.Text) })
		w.line()
		w.rich(b.Caption)
	case *tg.PageBlockBlockquoteBlocks:
		w.mark(wire.Entity{Type: "blockquote", Collapsed: b.Collapsed}, func() { w.blocks(b.Blocks) })
		w.line()
		w.rich(b.Caption)
	case *tg.PageBlockPullquote:
		w.mark(wire.Entity{Type: "blockquote"}, func() { w.rich(b.Text) })
		w.line()
		w.rich(b.Caption)
	case *tg.PageBlockList:
		for _, i := range b.Items {
			w.line()
			switch i := i.(type) {
			case *tg.PageListItemText:
				w.write(bullet("•", i.Checkbox, i.Checked))
				w.rich(i.Text)
			case *tg.PageListItemBlocks:
				w.write(bullet("•", i.Checkbox, i.Checked))
				w.item(i.Blocks)
			}
		}
	case *tg.PageBlockOrderedList:
		number := max(b.Start, 1)
		for _, i := range b.Items {
			w.line()
			switch i := i.(type) {
			case *tg.PageListOrderedItemText:
				w.write(bullet(listNumber(i.Num, number), i.Checkbox, i.Checked))
				w.rich(i.Text)
			case *tg.PageListOrderedItemBlocks:
				w.write(bullet(listNumber(i.Num, number), i.Checkbox, i.Checked))
				w.item(i.Blocks)
			}
			number++
		}
	case *tg.PageBlockTable:
		heading(b.Title)
		for _, row := range b.Rows {
			w.line()
			for i, cell := range row.Cells {
				if i > 0 {
					w.write(" | ")
				}
				w.rich(cell.Text)
			}
		}
	case *tg.PageBlockDetails:
		heading(b.Title)
		w.blocks(b.Blocks)
	case *tg.PageBlockPhoto:
		file(b.PhotoID, b.Caption)
	case *tg.PageBlockVideo:
		file(b.VideoID, b.Caption)
	case *tg.PageBlockAudio:
		file(b.AudioID, b.Caption)
	case *tg.PageBlockDocument:
		file(b.DocumentID, b.Caption)
	case *tg.PageBlockCover:
		w.block(b.Cover)
	case *tg.PageBlockCollage:
		w.blocks(b.Items)
		w.caption(b.Caption)
	case *tg.PageBlockSlideshow:
		w.blocks(b.Items)
		w.caption(b.Caption)
	case *tg.PageBlockEmbed:
		w.write(b.URL)
		w.caption(b.Caption)
	case *tg.PageBlockEmbedPost:
		w.write(b.Author)
		w.blocks(b.Blocks)
		w.caption(b.Caption)
	case *tg.PageBlockMap:
		w.caption(b.Caption)
	case *tg.PageBlockRelatedArticles:
		heading(b.Title)
		for _, a := range b.Articles {
			w.line()
			w.mark(wire.Entity{Type: "text_link", URL: a.URL}, func() { w.write(a.Title) })
		}
	}
}

// item keeps the first line of a list item next to its number.
func (w *richWriter) item(list []tg.PageBlockClass) {
	for i, b := range list {
		if i > 0 {
			w.line()
		}
		w.block(b)
	}
}

func bullet(sign string, checkbox, checked bool) string {
	switch {
	case checked:
		return sign + " [x] "
	case checkbox:
		return sign + " [ ] "
	}
	return sign + " "
}

func listNumber(given string, counted int) string {
	if given == "" {
		given = strconv.Itoa(counted)
	}
	return strings.TrimSuffix(given, ".") + "."
}
