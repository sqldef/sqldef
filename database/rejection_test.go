package database

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lib/pq"
)

func TestIsRejection(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{&pq.Error{Code: "42P07"}, true},
		{fmt.Errorf("wrapped: %w", &pq.Error{Code: "55P04"}), true},
		{&pq.Error{Code: "55P03"}, false},
		{&pq.Error{Code: "25P04"}, false},
		{&pq.Error{Code: "40P01"}, false},
		{&pq.Error{Code: "57014", Message: "canceling statement due to statement timeout"}, true},
		{&pq.Error{Code: "57014", Message: "canceling statement due to user request"}, false},
		{&pq.Error{Code: "57P01"}, false},
		{errors.New("connection reset by peer"), false},
	} {
		if got := IsRejection(test.err); got != test.want {
			t.Errorf("IsRejection(%v) = %v, want %v", test.err, got, test.want)
		}
	}
}
