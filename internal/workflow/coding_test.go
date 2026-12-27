package workflow

import "testing"

func TestPickup(t *testing.T) {
	for _, tc := range []struct {
		authorized, claimed, stopped bool
		want                         Action
	}{
		{true, false, false, Claim}, {false, false, false, Skip}, {true, true, false, Skip}, {true, false, true, Skip},
	} {
		if Pickup(tc.authorized, tc.claimed, tc.stopped).Action != tc.want {
			t.Fatal(tc)
		}
	}
}
func TestCoding(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*Coding)
		want Decision
	}{
		{"initial", func(c *Coding) { c.Turns = 0 }, Decision{Action: Prompt}},
		{"analysis only", func(*Coding) {}, Decision{Action: Prompt}},
		{"last turn", func(c *Coding) { c.Turns = 2 }, Decision{Block, "turn_limit"}},
		{"verified on last turn", func(c *Coding) { c.Turns = 2; c.Verified = true }, Decision{Action: Review}},
		{"already linked", func(c *Coding) { c.Turns = 0; c.Verified = true }, Decision{Block, "uncertain"}},
		{"duplicate", func(c *Coding) { c.Verified = true; c.Ambiguous = true }, Decision{Block, "ambiguous"}},
		{"stale", func(c *Coding) { c.SafeToContinue = false }, Decision{Block, "uncertain"}},
		{"revoked", func(c *Coding) { c.Authorized = false; c.Verified = true }, Decision{Block, "authorization"}},
		{"cancelled", func(c *Coding) { c.Stopped = true; c.Verified = true }, Decision{Block, "interrupted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Coding{Authorized: true, SafeToContinue: true, Turns: 1, Limit: 2}
			tc.set(&c)
			if c.Decide() != tc.want {
				t.Fatalf("got %+v", c.Decide())
			}
		})
	}
}
