package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"time"
)

var (
	adjectives = []string{"sweet", "ripe", "juicy", "fresh", "sleepy", "tiny", "brave", "lazy", "sunny", "fuzzy", "tangy", "golden"}
	fruits     = []string{"mango", "peach", "plum", "lychee", "papaya", "guava", "melon", "apricot", "pomelo", "kiwi", "fig", "yuzu"}
)

// randomName 은 --name 을 안 줬을 때 붙이는 이름이다. docker 의 "adjective_surname" 흉내.
func randomName() string {
	pick := func(list []string) string {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(list))))
		return list[n.Int64()]
	}
	return pick(adjectives) + "_" + pick(fruits)
}

func newID() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// humanDuration 은 "5 seconds", "3 minutes" 처럼 docker ps 의 STATUS 칸에 들어갈 표현을 만든다.
func humanDuration(d time.Duration) string {
	switch s := int(d.Seconds()); {
	case s < 1:
		return "Less than a second"
	case s == 1:
		return "1 second"
	case s < 60:
		return fmt.Sprintf("%d seconds", s)
	case s < 120:
		return "About a minute"
	case s < 3600:
		return fmt.Sprintf("%d minutes", s/60)
	case s < 7200:
		return "About an hour"
	case s < 48*3600:
		return fmt.Sprintf("%d hours", s/3600)
	default:
		return fmt.Sprintf("%d days", s/86400)
	}
}
