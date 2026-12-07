// Package echat holds what the e-chat.tech compatible APIs of all messengers
// share: e-chat's loose JSON and the error wording its clients match on.
package echat

import (
	"bytes"
	"encoding/json"
	"strings"
)

// FlexString accepts a JSON string or number; e-chat clients send IDs and
// phone numbers as both.
type FlexString string

func (f *FlexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = FlexString(s)
		return nil
	}
	if string(b) == "null" {
		return nil
	}
	*f = FlexString(b)
	return nil
}

// Error descriptions. Clients match on these words to choose between
// retrying and falling back to another channel, so keep them verbatim.
const (
	UserNotFound   = "User does not exist"
	TooManyReqs    = "Too many requests. try again later"
	SendError      = "Send error. Try again"
	NeedActivation = "Number requires activation"
	InvalidNumber  = "Invalid user number"
	InvalidAPIKey  = "Invalid API key"
)

// Digits keeps only the digits of a phone number.
func Digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}
