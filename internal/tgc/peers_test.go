package tgc

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// Имена — с сервера: в кэше может быть прежнее, а у человека с несколькими
// именами Username пуст.
func TestUsernames(t *testing.T) {
	var answer tg.UserClass
	c := &Conn{Peers: &PeerCache{data: newPeerData(), pending: newPeerData()}}
	c.Peers.Remember([]tg.UserClass{func() *tg.User {
		u := &tg.User{ID: 5, Username: "old"}
		u.SetAccessHash(7)
		u.SetUsername("old")
		return u
	}()}, nil)
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		if _, ok := in.(*tg.UsersGetUsersRequest); !ok {
			return fmt.Errorf("unexpected RPC %T", in)
		}
		out.(*tg.UserClassVector).Elems = []tg.UserClass{answer}
		return nil
	}))
	for name, tc := range map[string]struct {
		user tg.UserClass
		want []string
		ok   bool
	}{
		"сменил":    {&tg.User{ID: 5, Username: "new"}, []string{"new"}, true},
		"несколько": {&tg.User{ID: 5, Usernames: []tg.Username{{Active: true, Username: "a"}, {Username: "off"}, {Active: true, Username: "b"}}}, []string{"a", "b"}, true},
		"без имени": {&tg.User{ID: 5}, nil, true},
		"удалён":    {&tg.UserEmpty{ID: 5}, nil, false},
		"чужой":     {&tg.User{ID: 6, Username: "x"}, nil, false},
	} {
		answer = tc.user
		got, err := c.Usernames(context.Background(), 5)
		if (err == nil) != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}
