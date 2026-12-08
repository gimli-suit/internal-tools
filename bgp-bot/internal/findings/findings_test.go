package findings

import "testing"

func TestFingerprintIgnoresRewordedTitleAndSummary(t *testing.T) {
	// The model rewords its own prose between runs. Two reports of the same
	// underlying problem must fingerprint identically, or suppression never
	// fires and the alerts channel gets muted.
	first := Finding{
		Team:     "billing",
		Source:   "abacus",
		Class:    "stripe webhook timeout",
		Severity: "error",
		Title:    "Stripe webhooks are timing out",
		Summary:  "Several webhook deliveries exceeded the 30s budget.",
		Count:    12,
	}
	second := Finding{
		Team:     "billing",
		Source:   "abacus",
		Class:    "stripe webhook timeout",
		Severity: "critical",
		Title:    "Timeouts observed on Stripe webhook endpoint",
		Summary:  "Webhook deliveries are exceeding their deadline.",
		Count:    47,
	}

	if got, want := second.Fingerprint(), first.Fingerprint(); got != want {
		t.Errorf("fingerprint changed when only prose and counts changed:\n got %q\nwant %q", got, want)
	}
}

func TestFingerprintDistinguishesDifferentProblems(t *testing.T) {
	base := Finding{Team: "billing", Source: "abacus", Class: "stripe webhook timeout"}

	others := map[string]Finding{
		"different class":  {Team: "billing", Source: "abacus", Class: "invoice render failure"},
		"different source": {Team: "billing", Source: "legacy-billing", Class: "stripe webhook timeout"},
		"different team":   {Team: "identity", Source: "abacus", Class: "stripe webhook timeout"},
	}

	for name, other := range others {
		if other.Fingerprint() == base.Fingerprint() {
			t.Errorf("%s: fingerprint collided with base, both %q", name, base.Fingerprint())
		}
	}
}

func TestFingerprintNormalizesVariableDetail(t *testing.T) {
	// The model embeds request IDs, durations, and host numbers in the class
	// it reports. Left alone, every cycle looks like a brand new problem.
	cases := []struct {
		name string
		a, b string
	}{
		{"durations", "connection timeout after 30s", "connection timeout after 45s"},
		{"host ordinals", "abacus-7 refused connection", "abacus-12 refused connection"},
		{"uuids", "job 3f2504e0-4f89-11d3-9a0c-0305e82c3301 failed", "job 7b1a9c33-2e51-4a7b-bb12-9f0e1d4c8a55 failed"},
		{"case and spacing", "Stripe  Webhook Timeout", "stripe webhook timeout"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := Finding{Team: "billing", Source: "abacus", Class: tc.a}
			b := Finding{Team: "billing", Source: "abacus", Class: tc.b}
			if a.Fingerprint() != b.Fingerprint() {
				t.Errorf("%q and %q fingerprinted differently:\n %q\n %q", tc.a, tc.b, a.Fingerprint(), b.Fingerprint())
			}
		})
	}
}
