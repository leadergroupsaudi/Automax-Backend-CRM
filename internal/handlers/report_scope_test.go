package handlers

import (
	"context"
	"testing"

	"github.com/automax/backend/pkg/constants"
	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// Every report path that filters goes through injectReportScope. The data
// source has to leave it on the context: applyFilters picks the allowed-fields
// map with it and quietly falls back to the incident map when it is missing,
// so a users or CRM report loses every filter it was given. Two of the four
// paths forgot the call; this is the check that makes forgetting it impossible.
func TestInjectReportScopeCarriesTheDataSource(t *testing.T) {
	app := fiber.New()
	defer app.Shutdown()

	for _, source := range []string{"users", "incidents", "crm_lead"} {
		t.Run(source, func(t *testing.T) {
			c := app.AcquireCtx(&fasthttp.RequestCtx{})
			defer app.ReleaseCtx(c)

			h := &ReportHandler{}
			_, ctx := h.injectReportScope(c, context.Background(), source, nil)

			got, _ := ctx.Value(constants.ContextKeys.REPORT_DATA_SOURCE).(string)
			if got != source {
				t.Errorf("the context carries data source %q, want %q", got, source)
			}
		})
	}
}
