package serve

import (
	"context"
	"fmt"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/token"
)

// TokenSoon is how long before its end burner's token is an item of the
// attention list: a week, to make another.
const TokenSoon = 7 * 24 * time.Hour

// tokenAttention is section 6's list, as the token's watch uses it.
type tokenAttention interface {
	Raise(key, cause, remedy string)
	Clear(key string)
}

// tokenItem puts burner's token on the attention list when GitHub says it
// ends within TokenSoon, and takes it off when it doesn't: another token was
// set, or this one has no end GitHub tells of.
func tokenItem(att tokenAttention, at time.Time, known bool, from string, now time.Time) {
	if !known || at.Sub(now) > TokenSoon {
		att.Clear("token")
		return
	}
	which := "the one set with burner token set"
	remedy := "make a new fine-grained token with the same access (Administration, read and write, on the repositories served) and " +
		"give it to burner: burner token set, which reads it from standard input; burner doctor then checks it"
	if from == token.FromGH {
		which, remedy = "gh's", "sign gh in again (gh auth login), or give burner a token of its own with burner token set"
	}
	cause := fmt.Sprintf("burner's GitHub token (%s) %s: from then GitHub refuses it, and burner's jobs wait", which, api.ExpiryWords(at, now))
	if !at.After(now) {
		cause = fmt.Sprintf("burner's GitHub token (%s) %s: GitHub refuses it, and burner's jobs wait", which, api.ExpiryWords(at, now))
	}
	att.Raise("token", cause, remedy)
}

// watchToken keeps the token's item right: at start and every hour it asks
// GitHub something that costs nothing (ask), so that GitHub's word is of the
// token in use now, and reads what it said of the token's end (expires).
func watchToken(ctx context.Context, ask func(context.Context) error, expires func() (time.Time, bool), from func() string,
	att tokenAttention, now func() time.Time, every time.Duration) {
	for {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		ask(cctx) // a call that fails changes nothing: the last word stands
		cancel()
		at, known := expires()
		tokenItem(att, at, known, from(), now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
