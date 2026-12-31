package redis

import (
	"errors"
	"testing"

	"github.com/redis/go-redis/v9"
)

// Messages arriving while the subscriptions are being confirmed are kept.
func TestConfirmedKeepsMessages(t *testing.T) {
	replies := []any{&redis.Subscription{Kind: "subscribe"}, &redis.Message{Payload: "a"}, &redis.Message{Payload: "b"}, &redis.Subscription{Kind: "psubscribe"}, &redis.Message{Payload: "later"}}
	receive := func() (any, error) {
		if len(replies) == 0 {
			return nil, errors.New("refused")
		}
		r := replies[0]
		replies = replies[1:]
		return r, nil
	}
	early, err := confirmed(2, receive)
	if err != nil || len(early) != 2 || early[0].Payload != "a" || early[1].Payload != "b" || len(replies) != 1 {
		t.Errorf("early %v, %d replies left, %v", early, len(replies), err)
	}
	if _, err := confirmed(1, receive); err == nil {
		t.Error("the refusal was ignored")
	}
}
