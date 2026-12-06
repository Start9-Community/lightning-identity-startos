package admin

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/amount"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/lnurl"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/numfmt"
)

const (
	minPaySats        = lnurl.AbsoluteMinMsat / amount.MsatsPerSat
	maxPaySats        = lnurl.AbsoluteMaxMsat / amount.MsatsPerSat
	maxConnectionDays = 36_500
	minExpiryMinutes  = core.MinInvoiceExpirySeconds / 60
	maxExpiryMinutes  = core.MaxInvoiceExpirySeconds / 60
	maxFeeFloorSats   = core.MaxFeeLimitMinMsat / amount.MsatsPerSat
	ppmPerPercent     = 10_000
	maxFeePercent     = float64(core.MaxFeeLimitPPM) / ppmPerPercent
)

func formWhole(r *http.Request, field, label string, lo, hi int64) (int64, error) {
	return parseWhole(r.PostFormValue(field), label, lo, hi)
}

func formOptionalWhole(r *http.Request, field, label string, hi int64) (int64, error) {
	raw := r.PostFormValue(field)
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	return parseWhole(raw, label, 0, hi)
}

func parseWhole(raw, label string, lo, hi int64) (int64, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 63)
	if err != nil || int64(n) < lo || int64(n) > hi {
		return 0, fmt.Errorf("%s must be a whole number from %s to %s, in digits only", label, numfmt.GroupDigits(lo), numfmt.GroupDigits(hi))
	}
	return int64(n), nil
}
