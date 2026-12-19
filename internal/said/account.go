package said

import (
	"regexp"
)

// Шаблоны отказа по кредитам — как у бойцов (llmark tool/cmd/worker/codexaccounts.go): темп запросов важнее слов о
// квоте рядом и учётку не метит.
var (
	accountOutRe = regexp.MustCompile(`(?i)out of credits|usage limit|quota`)
	rateRe       = regexp.MustCompile(`(?i)rate limit|\b429\b|too many requests`)
)

// AccountOut — текст отказа говорит о кредитах учётки, а не о сети, темпе или модели.
func AccountOut(msg string) bool { return accountOutRe.MatchString(msg) && !rateRe.MatchString(msg) }
