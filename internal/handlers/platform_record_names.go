package handlers

import (
	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/i18n"
	"github.com/automax/backend/pkg/utils"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

const platformNamesMaxIDs = 500

type platformNamesRequest struct {
	Users  []string `json:"users"`
	Bodies []string `json:"bodies"`
}

type platformNamedBody struct {
	Name   string `json:"name"`
	NameAr string `json:"name_ar"`
}

type platformNamesResponse struct {
	Users  map[string]string      `json:"users"`
	Bodies map[string]platformNamedBody `json:"bodies"`
}

func platformParseIDList(raw []string) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	out := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := uuid.Parse(s)
		if err != nil || id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) == platformNamesMaxIDs {
			break
		}
	}
	return out
}

func (h *PlatformRecordHandler) Names(c *fiber.Ctx) error {
	if _, ok, err := platformActor(c); !ok {
		return err
	}
	var req platformNamesRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	ctx := c.UserContext()
	users, err := h.records.UserNames(ctx, platformParseIDList(req.Users))
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	bodies, err := h.records.BodyNames(ctx, platformParseIDList(req.Bodies))
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	out := platformNamesResponse{Users: map[string]string{}, Bodies: map[string]platformNamedBody{}}
	for id, name := range users {
		out.Users[id.String()] = name
	}
	for id, n := range bodies {
		out.Bodies[id.String()] = platformNamedBody{Name: n[0], NameAr: n[1]}
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "platform_names_loaded"), out)
}

type platformDirectoryBodyNode struct {
	repository.PlatformDirectoryBody
	Children []*platformDirectoryBodyNode `json:"children,omitempty"`
}

type platformDirectoryResponse struct {
	Users       []repository.PlatformDirectoryUser `json:"users"`
	Departments []*platformDirectoryBodyNode       `json:"departments"`
}

func platformBodyTree(rows []repository.PlatformDirectoryBody) []*platformDirectoryBodyNode {
	nodes := make(map[uuid.UUID]*platformDirectoryBodyNode, len(rows))
	for _, row := range rows {
		nodes[row.ID] = &platformDirectoryBodyNode{PlatformDirectoryBody: row}
	}
	roots := []*platformDirectoryBodyNode{}
	for _, row := range rows {
		n := nodes[row.ID]
		if row.ParentID != nil {
			if p, ok := nodes[*row.ParentID]; ok && p != n {
				p.Children = append(p.Children, n)
				continue
			}
		}
		roots = append(roots, n)
	}
	return roots
}

func (h *PlatformRecordHandler) Directory(c *fiber.Ctx) error {
	if _, ok, err := platformActor(c); !ok {
		return err
	}
	ctx := c.UserContext()
	users, err := h.records.DirectoryUsers(ctx)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	bodies, err := h.records.DirectoryBodies(ctx)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	if users == nil {
		users = []repository.PlatformDirectoryUser{}
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "platform_names_loaded"), platformDirectoryResponse{Users: users, Departments: platformBodyTree(bodies)})
}

func (h *PlatformRecordHandler) WorkflowStates(c *fiber.Ctx) error {
	if _, ok, err := platformActor(c); !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "workflow_id")
	if !ok {
		return err
	}
	ctx := c.UserContext()
	states, err := h.records.PlatformWorkflowStates(ctx, id)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	if states == nil {
		states = []models.WorkflowState{}
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "states_retrieved"), states)
}
