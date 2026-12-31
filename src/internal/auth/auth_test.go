package auth

import "testing"

func TestToken(t *testing.T) {
	if (Token{}).Matches("") {
		t.Error("the zero Token accepted an empty token")
	}
	if _, err := NewToken(""); err == nil {
		t.Error("empty token accepted")
	}
	token, _ := NewToken("secret")
	if !token.Matches("secret") || token.Matches("secre") || token.Matches("") {
		t.Error("wrong match")
	}
}
