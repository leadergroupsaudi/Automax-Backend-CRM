package handlers

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/internal/services"
	"github.com/automax/backend/pkg/constants"
	cstmContext "github.com/automax/backend/pkg/context"
	"github.com/automax/backend/pkg/i18n"
	"github.com/automax/backend/pkg/utils"
	"github.com/automax/backend/pkg/validation"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

type ReportHandler struct {
	service   services.ReportService
	userRepo  repository.UserRepository
	validator *validator.Validate
}

func NewReportHandler(service services.ReportService, userRepo repository.UserRepository) *ReportHandler {
	return &ReportHandler{
		service:   service,
		userRepo:  userRepo,
		validator: validator.New(),
	}
}

// incidentDataSources lists data sources that query the incidents table
// and support classification_id / location_id filtering.
var incidentDataSources = map[string]bool{
	"incidents":                 true,
	"requests":                  true,
	"users_performance":         true,
	"performance_department":    true,
	"performance_closure":       true,
	"performance_sla":           true,
	"performance_channel":       true,
	"locations_by_count":        true,
	"locations_by_status":       true,
	"classifications_by_count":  true,
	"classifications_by_status": true,
	"departments_by_count":      true,
	"departments_by_status":     true,
}

// injectReportScope applies all user-level report scoping when
// RESTRICT_REPORT_SCOPE=true. This mirrors the incident list handler:
//   - classification/location filtering (user's assigned set)
//   - my_record + viewable_roles (state-level visibility)
//   - view_department_only (department scoping)
//
// Returns the enriched filters and context. Super admins bypass all scoping
// unless RESTRICT_ADMIN_SCOPE=true.
// reportActorKey caches the loaded actor for the life of one request: the
// scope and the platform scope both want it, and it costs a query with its
// relations.
const reportActorKey = "reportActor"

// reportActor loads the caller with the relations a visibility scope is built
// from. It returns nil when there is no usable caller, and every scope built
// from nil is absent rather than permissive.
func (h *ReportHandler) reportActor(c *fiber.Ctx) *models.User {
	if cached, ok := c.Locals(reportActorKey).(*models.User); ok {
		return cached
	}
	userID, ok := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)
	if !ok || h.userRepo == nil {
		return nil
	}
	user, err := h.userRepo.FindByIDWithRelations(c.UserContext(), userID)
	if err != nil || user == nil {
		return nil
	}
	c.Locals(reportActorKey, user)
	return user
}

// reportColumnFields reduces a saved report's stored columns to the
// field-and-label pairs a query needs, in the stored order.
//
// It does not honour ReportColumnConfig.Visible: the builder never sets it, so
// every stored column has it false, and filtering on it would drop every
// column of every saved report.
func reportColumnFields(columns []models.ReportColumnConfig) []models.ColumnField {
	out := make([]models.ColumnField, 0, len(columns))
	for _, col := range columns {
		out = append(out, models.ColumnField{Field: col.Field, Label: col.Label, LabelAr: col.LabelAr})
	}
	return out
}

// reportQueryError turns a failure from a report query into a response. A data
// source the server does not serve is the caller naming something that does not
// exist, so it answers 400; everything else is ours and answers 500.
func reportQueryError(c *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, services.ErrUnsupportedDataSource),
		errors.Is(err, repository.ErrPlatformReportBadField),
		errors.Is(err, repository.ErrPlatformAggregateBadMetric):
		return utils.ErrorResponse(c, fiber.StatusBadRequest, err.Error())
	case errors.Is(err, repository.ErrPlatformReportUnscoped):
		// The caller could not be resolved, so nothing can be shown to them.
		return utils.ErrorResponse(c, fiber.StatusForbidden, i18n.T(c.UserContext(), "access_denied"))
	}
	return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
}

func (h *ReportHandler) injectReportScope(c *fiber.Ctx, ctx context.Context, dataSource string, filters []models.ReportFilterConfig) ([]models.ReportFilterConfig, context.Context) {
	// The data source rides along before any early return. applyFilters uses it
	// to pick the allowed-fields map, and falls back to the incident map when it
	// is absent - so a report on any other source silently loses every filter it
	// was given. Setting it here means the four paths that filter cannot forget
	// it; two of them already had.
	ctx = cstmContext.WithReportDataSource(ctx, dataSource)

	// A record type is a data source too, and the register's row-level rules
	// apply to a report on one exactly as they apply to the register. The
	// scope is built by platformScopeFilter - the same function the register
	// uses, not a second copy that could drift - and a report query without
	// one is refused rather than run unrestricted.
	if user := h.reportActor(c); user != nil {
		scope := &models.PlatformRecordFilter{}
		platformScopeFilter(scope, user)
		ctx = cstmContext.WithPlatformReportScope(ctx, scope)
	}

	if !strings.EqualFold(strings.TrimSpace(os.Getenv("RESTRICT_REPORT_SCOPE")), "true") {
		return filters, ctx
	}
	if !incidentDataSources[dataSource] {
		return filters, ctx
	}

	restrictAdminRole := strings.EqualFold(strings.TrimSpace(os.Getenv("RESTRICT_ADMIN_SCOPE")), "true")
	user := h.reportActor(c)
	if user == nil {
		return filters, ctx
	}
	userID := user.ID
	if user.IsSuperAdmin || (!restrictAdminRole && user.HasRole("admin")) {
		return filters, ctx
	}

	// ── Classification / location / department scoping ─────────────────
	noAccessSentinel := []interface{}{"00000000-0000-0000-0000-000000000000"}
	enforceAccessScope := strings.EqualFold(strings.TrimSpace(os.Getenv("ENFORCE_USER_ACCESS_SCOPE")), "true")

	scope := &models.ReportAccessScope{
		UserID:  userID,
		ViewAll: user.HasPermission("incidents:view_all"),
	}

	if enforceAccessScope {
		// Unified scoping: dept + classification + location via M2M
		// Mirrors applyUserAccessScope() in incident_handler.go

		// Departments
		var deptIDs []interface{}
		if user.HasPermission("incidents:view_department_only") {
			for _, id := range user.ScopeDepartmentIDs() {
				deptIDs = append(deptIDs, id.String())
			}
		} else {
			for _, d := range user.Departments {
				deptIDs = append(deptIDs, d.ID.String())
			}
		}
		if len(deptIDs) > 0 {
			filters = append(filters, models.ReportFilterConfig{
				Field:    "department_id",
				Operator: "in",
				Value:    deptIDs,
			})
		}

		// Classifications — always from M2M (empty = no restriction)
		if len(user.Classifications) > 0 {
			classIDs := make([]interface{}, 0, len(user.Classifications))
			for _, cls := range user.Classifications {
				classIDs = append(classIDs, cls.ID.String())
			}
			filters = append(filters, models.ReportFilterConfig{
				Field:    "classification_id",
				Operator: "in",
				Value:    classIDs,
			})
		}

		// Locations — always from M2M (empty = no restriction)
		if len(user.Locations) > 0 {
			locIDs := make([]interface{}, 0, len(user.Locations))
			for _, loc := range user.Locations {
				locIDs = append(locIDs, loc.ID.String())
			}
			filters = append(filters, models.ReportFilterConfig{
				Field:    "location_id",
				Operator: "in",
				Value:    locIDs,
			})
		}
	} else if user.HasPermission("incidents:view_department_only") {
		// Legacy: Department-scoped via DeptManager fields
		scope.ViewDepartmentOnly = true
		scope.DepartmentIDs = user.ScopeDepartmentIDs()

		if user.DeptManagerClassificationID != nil {
			filters = append(filters, models.ReportFilterConfig{
				Field:    "classification_id",
				Operator: "equals",
				Value:    user.DeptManagerClassificationID.String(),
			})
		}
		if user.DeptManagerLocationID != nil {
			filters = append(filters, models.ReportFilterConfig{
				Field:    "location_id",
				Operator: "equals",
				Value:    user.DeptManagerLocationID.String(),
			})
		}
	} else {
		// Legacy: Regular user — M2M classification/location, no department filter
		hasClassification := false
		hasLocation := false
		for _, f := range filters {
			if f.Field == "classification_id" && f.Value != nil {
				hasClassification = true
			}
			if f.Field == "location_id" && f.Value != nil {
				hasLocation = true
			}
		}

		if !hasClassification {
			classIDs := make([]interface{}, 0, len(user.Classifications))
			for _, cls := range user.Classifications {
				classIDs = append(classIDs, cls.ID.String())
			}
			if len(classIDs) == 0 {
				classIDs = noAccessSentinel
			}
			filters = append(filters, models.ReportFilterConfig{
				Field:    "classification_id",
				Operator: "in",
				Value:    classIDs,
			})
		}

		if !hasLocation {
			locIDs := make([]interface{}, 0, len(user.Locations))
			for _, loc := range user.Locations {
				locIDs = append(locIDs, loc.ID.String())
			}
			if len(locIDs) == 0 {
				locIDs = noAccessSentinel
			}
			filters = append(filters, models.ReportFilterConfig{
				Field:    "location_id",
				Operator: "in",
				Value:    locIDs,
			})
		}
	}

	roleIDs := make([]uuid.UUID, 0, len(user.Roles))
	for _, r := range user.Roles {
		roleIDs = append(roleIDs, r.ID)
	}
	scope.RoleIDs = roleIDs

	return filters, cstmContext.WithReportAccessScope(ctx, scope)
}

// Report CRUD

func (h *ReportHandler) CreateReport(c *fiber.Ctx) error {
	var req models.ReportCreateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	if validationErrors := validation.ValidateStruct(c.UserContext(), &req); len(validationErrors) != 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"success": false,
			"errors":  validationErrors,
		})
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	report, err := h.service.CreateReport(c.UserContext(), &req, userID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusCreated, i18n.T(c.UserContext(), "report_created"), report)
}

func (h *ReportHandler) GetReport(c *fiber.Ctx) error {
	idStr := c.Params("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_report_id"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	report, err := h.service.GetReport(c.UserContext(), id, userID)
	if err != nil {
		if errors.Is(err, services.ErrReportAccessDenied) {
			return utils.ErrorResponse(c, fiber.StatusForbidden, i18n.T(c.UserContext(), "access_denied"))
		}
		return utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "report_not_found"))
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_retrieved"), report)
}

func (h *ReportHandler) ListReports(c *fiber.Ctx) error {
	filter := &models.ReportFilter{}

	// Parse query parameters
	if page := c.Query("page"); page != "" {
		if p, err := strconv.Atoi(page); err == nil {
			filter.Page = p
		}
	}
	if filter.Page < 1 {
		filter.Page = 1
	}

	if limit := c.Query("limit"); limit != "" {
		if l, err := strconv.Atoi(limit); err == nil {
			filter.Limit = l
		}
	}
	if filter.Limit < 1 || filter.Limit > 100 {
		filter.Limit = 20
	}

	filter.Search = c.Query("search")

	if dataSource := c.Query("data_source"); dataSource != "" {
		filter.DataSource = &dataSource
	}

	if isPublic := c.Query("is_public"); isPublic != "" {
		pub := isPublic == "true"
		filter.IsPublic = &pub
	}

	// Reports are visible to their creator, plus anyone once marked public.
	// This applies to every user, including super admins.
	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)
	filter.VisibleToUserID = &userID

	reports, total, err := h.service.ListReports(c.UserContext(), filter)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	totalPages := (int(total) + filter.Limit - 1) / filter.Limit

	return c.JSON(fiber.Map{
		"success":     true,
		"data":        reports,
		"page":        filter.Page,
		"limit":       filter.Limit,
		"total_items": total,
		"total_pages": totalPages,
	})
}

func (h *ReportHandler) UpdateReport(c *fiber.Ctx) error {
	idStr := c.Params("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_report_id"))
	}

	var req models.ReportUpdateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	report, err := h.service.UpdateReport(c.UserContext(), id, &req, userID)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, err.Error())
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_updated"), report)
}

func (h *ReportHandler) DeleteReport(c *fiber.Ctx) error {
	idStr := c.Params("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_report_id"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	if err := h.service.DeleteReport(c.UserContext(), id, userID); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, err.Error())
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_deleted"), nil)
}

func (h *ReportHandler) DuplicateReport(c *fiber.Ctx) error {
	idStr := c.Params("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_report_id"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	report, err := h.service.DuplicateReport(c.UserContext(), id, userID)
	if err != nil {
		if errors.Is(err, services.ErrReportAccessDenied) {
			return utils.ErrorResponse(c, fiber.StatusForbidden, i18n.T(c.UserContext(), "access_denied"))
		}
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusCreated, i18n.T(c.UserContext(), "report_duplicated"), report)
}

// Report Execution

func (h *ReportHandler) ExecuteReport(c *fiber.Ctx) error {
	idStr := c.Params("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_report_id"))
	}

	var req models.ReportExecuteRequest
	if err := c.BodyParser(&req); err != nil {
		// Allow empty body for simple execution
		req = models.ReportExecuteRequest{}
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	// Fetch the saved report to get DataSource and stored filters for access scoping.
	report, err := h.service.GetReport(c.UserContext(), id, userID)
	if err != nil {
		if errors.Is(err, services.ErrReportAccessDenied) {
			return utils.ErrorResponse(c, fiber.StatusForbidden, i18n.T(c.UserContext(), "access_denied"))
		}
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	// Mirror the service's filter resolution: use request filters if provided, else stored.
	filters := report.Config.Filters
	if len(req.Filters) > 0 {
		filters = req.Filters
	}
	scopedFilters, ctx := h.injectReportScope(c, c.UserContext(), report.DataSource, filters)
	req.Filters = scopedFilters
	// A saved report's columns have to reach the query the same way an ad-hoc
	// one's do: rows come back keyed by column label, so a query that does not
	// know the columns returns rows nothing can read.
	ctx = cstmContext.WithReportColumns(ctx, reportColumnFields(report.Config.Columns))
	result, err := h.service.ExecuteReport(ctx, id, &req, userID)
	if err != nil {
		return reportQueryError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_executed"), result)
}

func (h *ReportHandler) PreviewReport(c *fiber.Ctx) error {
	var req models.ReportCreateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	if req.DataSource == "" {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "data_source_required"))
	}
	scopedFilters, ctx := h.injectReportScope(c, c.UserContext(), req.DataSource, req.Config.Filters)
	req.Config.Filters = scopedFilters
	result, err := h.service.PreviewReport(ctx, &req)
	if err != nil {
		return reportQueryError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "preview_generated"), result)
}

func (h *ReportHandler) QueryReport(c *fiber.Ctx) error {
	var req models.ReportQueryRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	if req.DataSource == "" {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "data_source_required"))
	}

	if len(req.Columns) == 0 {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "columns_required"))
	}

	// Set defaults
	if req.Page < 1 {
		req.Page = 1
	}
	if req.Limit < 1 || req.Limit > 1000 {
		req.Limit = 50
	}

	scopedFilters, ctx := h.injectReportScope(c, c.UserContext(), req.DataSource, req.Filters)
	req.Filters = scopedFilters
	ctx = cstmContext.WithReportColumns(ctx, req.Columns)
	ctx = cstmContext.WithReportTimezone(ctx, req.Timezone)
	result, err := h.service.QueryReport(ctx, &req)
	if err != nil {
		return reportQueryError(c, err)
	}

	return c.JSON(result)
}

// AggregateReport answers one grouped question: how many records per group and
// the metric over them. A dashboard built on the query endpoint would add up a
// PAGE of rows in the browser, which is the wrong number and looks like the
// right one.
func (h *ReportHandler) AggregateReport(c *fiber.Ctx) error {
	var req models.ReportAggregateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	if validationErrors := validation.ValidateStruct(c.UserContext(), &req); validationErrors != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"success": false,
			"errors":  validationErrors,
		})
	}

	scopedFilters, ctx := h.injectReportScope(c, c.UserContext(), req.DataSource, req.Filters)
	req.Filters = scopedFilters
	rows, err := h.service.AggregateReport(ctx, &req)
	if err != nil {
		return reportQueryError(c, err)
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "report_executed"), rows)
}

func (h *ReportHandler) ExportReport(c *fiber.Ctx) error {
	var req models.ReportExportRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	if validationErrors := validation.ValidateStruct(c.UserContext(), &req); validationErrors != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"success": false,
			"errors":  validationErrors,
		})
	}

	// Use timezone from top-level field, fall back to options.timezone
	tz := req.Timezone
	if tz == "" && req.Options != nil {
		tz = req.Options.Timezone
	}
	scopedFilters, ctx := h.injectReportScope(c, c.UserContext(), req.DataSource, req.Filters)
	req.Filters = scopedFilters
	ctx = cstmContext.WithReportColumns(ctx, req.Columns)
	ctx = cstmContext.WithReportTimezone(ctx, tz)
	data, filename, contentType, err := h.service.ExportReport(ctx, &req)
	if err != nil {
		return reportQueryError(c, err)
	}

	c.Set("Content-Type", contentType)
	c.Set("Content-Disposition", "attachment; filename="+filename)
	return c.Send(data)
}

func (h *ReportHandler) GetExecutionHistory(c *fiber.Ctx) error {
	idStr := c.Params("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_report_id"))
	}

	page, _ := strconv.Atoi(c.Query("page", "1"))
	limit, _ := strconv.Atoi(c.Query("limit", "20"))

	page = max(page, 1)
	if limit < 1 || limit > 100 {
		limit = 20
	}

	executions, total, err := h.service.GetExecutionHistory(c.UserContext(), id, page, limit)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	totalPages := (int(total) + limit - 1) / limit

	return c.JSON(fiber.Map{
		"success":     true,
		"data":        executions,
		"page":        page,
		"limit":       limit,
		"total_items": total,
		"total_pages": totalPages,
	})
}

// Metadata

func (h *ReportHandler) GetDataSources(c *fiber.Ctx) error {
	// The catalogue is filtered to the record types this caller may read, so
	// it needs the same scope a query does. Without one the engine's types are
	// left out entirely rather than all offered.
	ctx := c.UserContext()
	if user := h.reportActor(c); user != nil {
		scope := &models.PlatformRecordFilter{}
		platformScopeFilter(scope, user)
		ctx = cstmContext.WithPlatformReportScope(ctx, scope)
	}
	dataSources := h.service.GetDataSources(ctx)
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "data_sources_retrieved"), dataSources)
}
