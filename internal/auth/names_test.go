package auth

import (
	"errors"
	"testing"
)

func TestRudeNames(t *testing.T) {
	for _, name := range []string{"Njeri", "Nova 7", "Scunthorpe", "Cassandra", "Wanjikũ", "Zoë", "夜空"} {
		if _, err := CleanName(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"fuck", "FuCk you", "sh1t", "f-u-c-k", "f u c k"} {
		if _, err := CleanName(name); !errors.Is(err, ErrRudeName) {
			t.Errorf("%s was let through (%v)", name, err)
		}
	}
}
