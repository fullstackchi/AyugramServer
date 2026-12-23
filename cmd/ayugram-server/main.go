// Command ayugram-server keeps deleted and edited Telegram messages for the
// owner's AyuGram. See README.md.
package main

import (
	"os"

	"github.com/gotd/td/telegram"

	"ayugram-server/app"
)

func main() { os.Exit(app.Main(os.Args[1:], telegram.Options{})) }
