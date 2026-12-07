package sources

import (
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/connector"
)

func TestHealthOf(t *testing.T) {
	st := func(alias, state string) AccountStatus {
		return AccountStatus{Account: Account{Alias: alias}, State: state, Detail: state}
	}
	for _, c := range []struct {
		name string
		sts  []AccountStatus
		want connector.HealthStatus
	}{
		{"none", nil, connector.StatusDown},
		{"all ok", []AccountStatus{st("a", AccountOK), st("b", AccountOK)}, connector.StatusOK},
		{"starting", []AccountStatus{st("a", AccountStarting)}, connector.StatusDegraded},
		{"one failing", []AccountStatus{st("a", AccountOK), st("b", AccountAuthError)}, connector.StatusDegraded},
		{"all failing", []AccountStatus{st("a", AccountError), st("b", AccountStarting)}, connector.StatusDown},
	} {
		if got := HealthOf(c.sts, "no account").Status; got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if d := HealthOf([]AccountStatus{st("a", AccountOK), st("b", AccountError)}, "").Detail; d != "b: error" {
		t.Errorf("detail %q", d)
	}
}
