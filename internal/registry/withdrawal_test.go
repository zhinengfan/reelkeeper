package registry

import "testing"

func TestRestoredWithdrawalDoesNotApply(t *testing.T) {
	season, episode := 1, 2
	at := int64(1700000000)
	for _, marker := range []Withdrawal{
		{TMDBID: 7, Scope: WithdrawalScopeTitle},
		{TMDBID: 7, Scope: WithdrawalScopeEpisode, Season: &season, Episode: &episode},
	} {
		t.Run(marker.Scope, func(t *testing.T) {
			if !WithdrawalApplies(&marker, 7, season, episode) {
				t.Fatal("active withdrawal did not apply")
			}
			marker.RestoredAt = &at
			if WithdrawalApplies(&marker, 7, season, episode) {
				t.Fatal("restored withdrawal still applies")
			}
		})
	}
}
