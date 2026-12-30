package handlers

import (
	"context"
	"strconv"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/internal/services"
	"github.com/automax/backend/pkg/constants"
	cstmContext "github.com/automax/backend/pkg/context"
	"github.com/automax/backend/pkg/i18n"
	"github.com/automax/backend/pkg/utils"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

type ReportTemplateHandler struct {
	templateService services.ReportTemplateService
	// userRepo resolves the caller so a generated report can be scoped to
	// what they are allowed to see. A record type's rows are refused outright
	// without a scope, so a renderer with no way to build one could only ever
	// render the legacy sources.
	userRepo repository.UserRepository
}

func NewReportTemplateHandler(
	templateService services.ReportTemplateService,
	userRepo repository.UserRepository,
) *ReportTemplateHandler {
	return &ReportTemplateHandler{
		templateService: templateService,
		userRepo:        userRepo,
	}
}

// withTemplateReportScope attaches the caller's row-level visibility, built by
// the same platformScopeFilter the register uses, so a branded export shows
// exactly the rows its reader could have seen in the register itself.
func (h *ReportTemplateHandler) withTemplateReportScope(c *fiber.Ctx, ctx context.Context, dataSource string) context.Context {
	ctx = cstmContext.WithReportDataSource(ctx, dataSource)
	if h.userRepo == nil {
		return ctx
	}
	userID, ok := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)
	if !ok {
		return ctx
	}
	user, err := h.userRepo.FindByIDWithRelations(c.UserContext(), userID)
	if err != nil || user == nil {
		return ctx
	}
	scope := &models.PlatformRecordFilter{}
	platformScopeFilter(scope, user)
	return cstmContext.WithPlatformReportScope(ctx, scope)
}

// CreateTemplate creates a new report template
func (h *ReportTemplateHandler) CreateTemplate(c *fiber.Ctx) error {
	var req models.ReportTemplateCreateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	template, err := h.templateService.CreateTemplate(c.UserContext(), &req, userID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusCreated, i18n.T(c.UserContext(), "report_template_created"), template)
}

// GetTemplate retrieves a template by ID
func (h *ReportTemplateHandler) GetTemplate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_template_id"))
	}

	template, err := h.templateService.GetTemplate(c.UserContext(), id)
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "report_template_not_found"))
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_template_retrieved"), template)
}

// ListTemplates lists all templates with optional filters
func (h *ReportTemplateHandler) ListTemplates(c *fiber.Ctx) error {
	filter := &models.ReportTemplateFilter{
		Search: c.Query("search"),
		Page:   c.QueryInt("page", 1),
		Limit:  c.QueryInt("limit", 20),
	}

	if c.Query("is_public") != "" {
		isPublic := c.Query("is_public") == "true"
		filter.IsPublic = &isPublic
	}

	templates, total, err := h.templateService.ListTemplates(c.UserContext(), filter)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.PaginatedSuccessResponse(c, templates, filter.Page, filter.Limit, total)
}

// UpdateTemplate updates an existing template
func (h *ReportTemplateHandler) UpdateTemplate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_template_id"))
	}

	var req models.ReportTemplateUpdateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	template, err := h.templateService.UpdateTemplate(c.UserContext(), id, &req, userID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_template_updated"), template)
}

// DeleteTemplate deletes a template
func (h *ReportTemplateHandler) DeleteTemplate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_template_id"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	if err := h.templateService.DeleteTemplate(c.UserContext(), id, userID); err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "report_template_deleted"), nil)
}

// DuplicateTemplate creates a copy of an existing template
func (h *ReportTemplateHandler) DuplicateTemplate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_template_id"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	template, err := h.templateService.DuplicateTemplate(c.UserContext(), id, userID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusCreated, i18n.T(c.UserContext(), "report_template_duplicated"), template)
}

// SetDefaultTemplate sets a template as the default
func (h *ReportTemplateHandler) SetDefaultTemplate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_template_id"))
	}

	if err := h.templateService.SetDefaultTemplate(c.UserContext(), id); err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "default_template_set"), nil)
}

// GetDefaultTemplate retrieves the default template
func (h *ReportTemplateHandler) GetDefaultTemplate(c *fiber.Ctx) error {
	template, err := h.templateService.GetDefaultTemplate(c.UserContext())
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "no_default_template"))
	}

	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "default_template_retrieved"), template)
}

// GenerateReport generates a report from a template
func (h *ReportTemplateHandler) GenerateReport(c *fiber.Ctx) error {
	var req models.GenerateReportRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	userID := c.Locals(constants.ContextKeys.UserID).(uuid.UUID)

	ctx := cstmContext.WithReportTimezone(c.UserContext(), req.Timezone)
	ctx = h.withTemplateReportScope(c, ctx, req.DataSource)
	data, filename, contentType, err := h.templateService.GenerateReport(ctx, &req, userID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	c.Set("Content-Type", contentType)
	c.Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	c.Set("Content-Length", strconv.Itoa(len(data)))

	return c.Send(data)
}

// PreviewTemplate generates a preview of a template
func (h *ReportTemplateHandler) PreviewTemplate(c *fiber.Ctx) error {
	var req struct {
		Template   models.TemplateConfig `json:"template"`
		DataSource string                `json:"data_source"`
		Limit      int                   `json:"limit"`
	}

	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}

	if req.Limit == 0 {
		req.Limit = 10
	}

	ctx := h.withTemplateReportScope(c, c.UserContext(), req.DataSource)
	data, err := h.templateService.PreviewTemplate(ctx, &req.Template, req.DataSource, req.Limit)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}

	c.Set("Content-Type", "application/pdf")
	c.Set("Content-Disposition", "inline; filename=\"preview.pdf\"")

	return c.Send(data)
}
