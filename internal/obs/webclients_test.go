package obs_test

import (
	"maps"
	"testing"

	"github.com/thehappieco/mailie/internal/obs"
)

func TestEveryOAuthClientIsServedInExactlyOneStateAtEveryScrape(t *testing.T) {
	m := obs.NewMetrics()
	states := []string{"unset", "proved", "rejected"}
	now := map[string]string{"google_web": "unset", "microsoft_web": "proved"}
	if err := m.WatchOAuthClients(states, func() map[string]string { return maps.Clone(now) }); err != nil {
		t.Fatal(err)
	}
	// served is the state each client is 1 in, every state it has a series
	// for counted.
	served := func() (ones map[string]string, series int) {
		t.Helper()
		families, err := m.Registry().Gather()
		if err != nil {
			t.Fatal(err)
		}
		ones = map[string]string{}
		for _, f := range families {
			if f.GetName() != "mailserver_oauth_client_state" {
				continue
			}
			for _, metric := range f.GetMetric() {
				series++
				labels := map[string]string{}
				for _, l := range metric.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				switch metric.GetGauge().GetValue() {
				case 1:
					ones[labels["client"]] += labels["state"]
				case 0:
				default:
					t.Errorf("%v is %v", labels, metric.GetGauge().GetValue())
				}
			}
		}
		return ones, series
	}

	if ones, series := served(); series != 6 || !maps.Equal(ones, now) {
		t.Errorf("%d series, in %v; want %v", series, ones, now)
	}
	now["google_web"] = "rejected"
	if ones, series := served(); series != 6 || !maps.Equal(ones, now) {
		t.Errorf("once one moved: %d series, in %v; want %v", series, ones, now)
	}
	if err := m.WatchOAuthClients(states, func() map[string]string { return now }); err == nil {
		t.Error("the gauge was registered twice")
	}
}
