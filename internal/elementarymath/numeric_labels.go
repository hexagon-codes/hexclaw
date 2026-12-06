package elementarymath

import (
	"math/big"
	"strings"
)

// IsNumericLabelSequence 识别只有数值的观察，不能据此认定原图是一道纯计算题。
func IsNumericLabelSequence(source string) bool {
	fields := strings.Fields(source)
	if len(fields) == 0 {
		return false
	}
	for _, field := range fields {
		if _, ok := new(big.Rat).SetString(strings.Trim(field, "()")); !ok {
			return false
		}
	}
	return true
}
