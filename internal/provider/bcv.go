package provider

import (
	"errors"
	"fmt"
	"time"

	"github.com/nanezx/ve-xchange-api/internal/rates"
)

// ValidateBCVPublication checks that the response's effective date corresponds
// to the next business day in the given location. It is used by the worker's
// BusinessWindow to reject stale BCV pages.
func ValidateBCVPublication(response rates.PriceResponse, now time.Time, loc *time.Location) error {
	if response.EffectiveDate == nil {
		return errors.New("BCV response is missing its effective date")
	}

	expected := nextBusinessDate(now, loc)
	effectiveDate := *response.EffectiveDate
	if effectiveDate.Year() != expected.Year() ||
		effectiveDate.Month() != expected.Month() ||
		effectiveDate.Day() != expected.Day() {
		return fmt.Errorf("BCV effective date %s does not match expected %s",
			effectiveDate.Format(time.DateOnly), expected.Format(time.DateOnly))
	}
	return nil
}

// staticHolidays are Venezuelan banking holidays that fall on the same day every
// year. Easter-dependent holidays (Carnival, Holy Week) are not included and
// can be added at a later stage via an external mechanism.
var staticHolidays = map[string]struct{}{
	"01-01": {}, // Año Nuevo
	"03-19": {}, // San José (Bancario)
	"05-01": {}, // Día del Trabajador
	"06-24": {}, // Batalla de Carabobo
	"06-29": {}, // San Pedro y San Pablo (Bancario)
	"07-05": {}, // Firma del Acta de Independencia
	"07-24": {}, // Natalicio de Simón Bolívar
	"10-26": {}, // San José Gregorio Hernández (Bancario)
	"10-12": {}, // Día de la Resistencia Indígena
	"12-24": {}, // Nochebuena
	"12-25": {}, // Navidad
	"12-31": {}, // Fin de Año
}

func isBankingHoliday(d time.Time) bool {
	_, ok := staticHolidays[d.Format("01-02")]
	return ok
}

func isWeekend(d time.Time) bool {
	return d.Weekday() == time.Saturday || d.Weekday() == time.Sunday
}

func nextBusinessDate(now time.Time, loc *time.Location) time.Time {
	date := now.In(loc).AddDate(0, 0, 1)
	for isWeekend(date) || isBankingHoliday(date) {
		date = date.AddDate(0, 0, 1)
	}
	return time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
}
