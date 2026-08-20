package wxclaw

import (
	"regexp"
	"strings"
)

const (
	DefaultBotAgent = "OpenClaw"
	MaxBotAgentLen  = 256
)

var (
	reProduct     = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,32}/[A-Za-z0-9_.+\-]{1,32}$`)
	reCommentChar = regexp.MustCompile(`^[\x20-\x27\x2A-\x7E]{1,64}$`)
)

// SanitizeBotAgent sanitizes a user-supplied botAgent string into a wire-safe UA format.
// Grammar:
//
//	bot_agent = product *( SP product )
//	product   = name "/" version [ SP "(" comment ")" ]
//	name      = 1*32( ALPHA / DIGIT / "_" / "." / "-" )
//	version   = 1*32( ALPHA / DIGIT / "_" / "." / "+" / "-" )
//	comment   = 1*64( printable ASCII minus "(" ")" )
func SanitizeBotAgent(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultBotAgent
	}

	rawTokens := strings.Fields(trimmed)
	var tokens []string
	for i := 0; i < len(rawTokens); i++ {
		tok := rawTokens[i]
		if strings.HasPrefix(tok, "(") && !strings.HasSuffix(tok, ")") {
			acc := tok
			for i+1 < len(rawTokens) && !strings.HasSuffix(acc, ")") {
				i++
				acc += " " + rawTokens[i]
			}
			tokens = append(tokens, acc)
		} else {
			tokens = append(tokens, tok)
		}
	}

	var valid []string
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "(") && strings.HasSuffix(tok, ")") {
			if len(valid) == 0 {
				continue
			}
			comment := tok[1 : len(tok)-1]
			if reCommentChar.MatchString(comment) {
				valid[len(valid)-1] = valid[len(valid)-1] + " " + tok
			}
		} else if reProduct.MatchString(tok) {
			valid = append(valid, tok)
		}
	}

	if len(valid) == 0 {
		return DefaultBotAgent
	}

	result := strings.Join(valid, " ")
	if len(result) > MaxBotAgentLen {
		return DefaultBotAgent
	}
	return result
}
