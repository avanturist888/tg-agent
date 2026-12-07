package core

import (
	"testing"

	"tgagent/internal/config"
)

// Последний id ленты — и с id MAX больше 2⁵³; старее последнего не
// дописывается.
func TestFeedLastAndAppend(t *testing.T) {
	old := config.Root
	config.Root = t.TempDir()
	t.Cleanup(func() { config.Root = old })
	s := &config.Settings{}
	cases := map[string]struct {
		ids  []int
		want int
	}{
		"plain": {[]int{1, 22, 333}, 333},
		"long":  {[]int{117511795352424548, 117511795352424549}, 117511795352424549},
		"empty": {nil, 0},
	}
	for name, c := range cases {
		if _, err := appendNewer(s, name, c.ids); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range cases {
		if got := FeedLast(s, name); got != c.want {
			t.Errorf("%s: %d, ждали %d", name, got, c.want)
		}
	}
	if n, err := appendNewer(s, "plain", []int{300, 334, 335}); err != nil || n != 2 {
		t.Fatalf("дописано %d (%v), ждали 2: старее последнего не пишем", n, err)
	}
	if got := idsAfter(s, "plain", 22); len(got) != 3 || got[0] != 333 || got[2] != 335 {
		t.Fatalf("после 22: %v", got)
	}
}
