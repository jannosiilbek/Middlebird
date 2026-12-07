package sources

import (
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// HealthOf is a source connector's health from its accounts' states: ok
// when every account is ok; degraded while some account is starting or
// failing but another works, or all are still starting; down when none
// works and one has failed, or when there is no account (none says why).
func HealthOf(sts []AccountStatus, none string) connector.Health {
	if len(sts) == 0 {
		return connector.Health{Status: connector.StatusDown, Detail: none}
	}
	var ok, failed int
	var bad []string
	for _, st := range sts {
		switch st.State {
		case AccountOK:
			ok++
			continue
		case AccountAuthError, AccountError:
			failed++
		}
		bad = append(bad, st.Account.Alias+": "+st.Detail)
	}
	h := connector.Health{Status: connector.StatusOK}
	switch {
	case len(bad) == 0:
		return h
	case ok == 0 && failed > 0:
		h.Status = connector.StatusDown
	default:
		h.Status = connector.StatusDegraded
	}
	h.Detail = strings.Join(bad, "; ")
	return h
}
