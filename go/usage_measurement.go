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

type workBuddyUsage struct {
	Credit *float64 `json:"credit"`
}

func (u workBuddyUsage) credits() *float64 {
	if u.Credit == nil || *u.Credit < 0 {
		return nil
	}
	return u.Credit
}

func readWorkBuddyCredits(usage json.RawMessage) *float64 {
	var u workBuddyUsage
	if json.Unmarshal(usage, &u) != nil {
		return nil
	}
	return u.credits()
}

func streamWorkBuddyCredits(data []byte) *float64 {
	var frame struct {
		Usage workBuddyUsage `json:"usage"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return nil
	}
	return frame.Usage.credits()
}

func creditMeasurements(credits *float64) []usageMeasurement {
	if credits == nil {
		return nil
	}
	// CPA adds the plugin ID namespace. Report the raw amount, not a dollar
	// estimate or the account's remaining quota. An explicit zero is data.
	return []usageMeasurement{{Name: "credits", Value: credits, Unit: "credits"}}
}
