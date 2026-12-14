package main

import "encoding/json"

// usageMeasurement is CPA's optional executor RPC measurement wire type
// (bc842e5). Keep it local so the plugin can use the existing SDK/schema and
// older hosts can continue to ignore the additive field.
type usageMeasurement struct {
	Name  string   `json:"name"`
	Value *float64 `json:"value"`
	Unit  string   `json:"unit,omitempty"`
}

// Optional usage must never invalidate a refusal in the same event.
func reportedCredits(raw json.RawMessage) *float64 {
	var u struct {
		Credit *float64 `json:"credit"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil || u.Credit == nil || *u.Credit < 0 {
		return nil
	}
	return u.Credit
}

func creditMeasurements(credits *float64) []usageMeasurement {
	if credits == nil {
		return nil
	}
	// CPA adds the plugin ID namespace. Report the raw amount, not a dollar
	// estimate or the account's remaining quota. An explicit zero is data.
	return []usageMeasurement{{Name: "credits", Value: credits, Unit: "credits"}}
}
