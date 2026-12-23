package recorder

import (
	"testing"

	"github.com/gotd/td/tg"
)

// What terminal_test.go needs. It is in another package, because it imports
// app, and app imports this package.

type Fake = fake

const FakeAPIHash = apiHash

func NewFake(t testing.TB) *Fake { return newFake(t) }

// Join adds a person with a two-step password.
func (f *fake) Join(phone string, id int64, password string) {
	f.SetPassword(f.Add(phone, id), password, "a pet")
}

// Logins returns how many devices are logged in.
func (f *fake) Logins() int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.Telegram.Logins)
}

func (f *fake) Online(id int64) bool { return f.Follows(id) }

func (f *fake) Restart() { f.Forget() }

// Message sends a message from Alice to a person. Without a text it is deleted.
func (f *fake) Message(phone string, id int, text string) {
	if text == "" {
		f.Happen(f.People[phone], 'd', id, nil)
		return
	}
	f.Happen(f.People[phone], 'n', id, fromAlice(id, text))
}

func (f *fake) Freeze(phone string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	p := f.People[phone]
	p.Frozen = true
	f.Push(p, &tg.UpdateConfig{})
}
