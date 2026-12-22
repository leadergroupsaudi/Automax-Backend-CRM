package database

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	platformDirDrfStepKey       = "dir_drf_rework"
	platformDirDrfRetireStepKey = "dir_drf_retire_drafting"
	platformDirDrfRollupStepKey = "dir_drf_status_rollup"
	platformDirDrfFixesStepKey  = "dir_drf_cff_fixes"
	platformDirDrfRegisterStep  = "dir_drf_register"
	platformDirDrfClosureStep   = "dir_drf_closure_fields"
	platformDirDrfReasonsStep   = "dir_drf_reasons"
	platformDirDrfNonCoopStep   = "dir_drf_non_cooperation"
	platformDirDrfMeetingStep   = "dir_drf_noncoop_meeting"
	platformDirDrfRaiseHEStep   = "dir_drf_noncoop_raise_he"
	platformDirDrfEvidenceStep  = "dir_drf_closure_evidence"
	platformDirDrfReceiptStep   = "dir_drf_receipt_form"
	platformDirDrfBodiesStep    = "dir_drf_assignment_bodies"
	platformDirDrfKindPlanStep  = "dir_drf_plan_for_decisions"
	platformDirDrfPreviousStep  = "dir_drf_previous_link"
	platformDirDrfAssigneeStep  = "dir_drf_assignment_assignee"
	platformDirDrfAdminViewStep = "dir_drf_platform_admin_view"
	platformPreviousLinkKey     = "platform_directive_previous"
)

type platformDirDrfStep struct {
	key  string
	run  func(*gorm.DB) error
	done string
}

var platformDirDrfSteps = []platformDirDrfStep{
	{platformDirDrfStepKey, platformSeedDirDrf, "record types reshaped to the Directives and Decisions CFF"},
	{platformDirDrfRetireStepKey, platformDDRetireDrafting, "Draft Decision Study, Decision Record and Objection retired"},
	{platformDirDrfRollupStepKey, platformDDStatusRollup, "parent status follows obstacles, assignments and the active plan"},
	{platformDirDrfFixesStepKey, platformDDCFFFixes, "managers, receipt, assignment bodies, task plans and approving entity"},
	{platformDirDrfRegisterStep, platformDDRegister, "completion roll-up, primary assignment, obstacle log and task defaults"},
	{platformDirDrfClosureStep, platformDDClosureFields, "closure outcome asked at Closed so a decision completes when its assignments do"},
	{platformDueWarningStepKey, platformEnableDueWarning, "due date warnings turned on for decisions and assignments"},
	{platformDueEscalationStepKey, platformEnableDueEscalation, "late escalation turned on for decisions and assignments"},
	{platformDirDrfReasonsStep, platformDDReasons, "late items need a reason and a corrective action; date, owner and scope changes need a reason; task owners start their tasks"},
	{platformDirDrfNonCoopStep, platformDDNonCooperation, "task owners report an assistant who does not cooperate, inside the task"},
	{platformDirDrfMeetingStep, platformDDNonCoopMeeting, "the Executive Office summons both parties, records the meeting and escalates when it is not resolved"},
	{platformDirDrfRaiseHEStep, platformDDNonCoopRaiseHE, "only the Executive Office raises an unresolved dispute to H.E. and records his direction on his behalf"},
	{platformDirDrfEvidenceStep, platformDDClosureEvidence, "a decision cannot close without its completion evidence"},
	{platformDirDrfReceiptStep, platformDDReceiptForm, "receipt asks for the point of contact and optional notes; the receipt date is set to today"},
	{platformDirDrfBodiesStep, platformDDAssignmentBodies, "supporting user defaults to the department head and can be changed; assignment due dates stay within the parent's; a record leaves Draft only with its owning-body assignment"},
	{platformDirDrfKindPlanStep, platformDDPlanForDecisions, "the Plan field applies to decisions only; a directive never takes the plan route"},
	{platformDirDrfPreviousStep, platformDDPreviousLink, "a selected previous decision or directive is saved as a link between the two records"},
	{platformDirDrfAssigneeStep, platformDDAssignmentAssignee, "an assignment's assigned user is its point of contact, or the supporting user before receipt"},
	{platformDirDrfAdminViewStep, platformDDAdminView, "the EO Administrator can view every EO record, of every department and classification"},
}

var platformDDRetiredDraftingTypes = []string{platformDraftStudyTypeKey, platformDecisionTypeKey, platformObjectionTypeKey}

const (
	platformObstacleTypeKey       = "platform_obstacle"
	platformObstacleLinkKey       = "platform_obstacle_parent"
	platformRetiredWorkflowSuffix = "_v1"
)

const (
	platformDDPriorityOptions = `{"options":[` +
		`{"value":"critical","label":"Critical","label_ar":"حرج"},` +
		`{"value":"high","label":"High","label_ar":"عالي"},` +
		`{"value":"medium","label":"Medium","label_ar":"متوسط"},` +
		`{"value":"low","label":"Low","label_ar":"منخفض"}]}`
	platformDDSourceOptions = `{"options":[` +
		`{"value":"secretary_general","label":"Secretary General","label_ar":"الأمين العام"},` +
		`{"value":"meeting","label":"Meeting","label_ar":"اجتماع"}]}`
	platformDDRecordKindOptions = `{"options":[` +
		`{"value":"decision","label":"Decision","label_ar":"قرار"},` +
		`{"value":"directive","label":"Directive","label_ar":"توجيه"}]}`
	platformDDPlanOptions = `{"options":[` +
		`{"value":"plan","label":"Plan","label_ar":"خطة"},` +
		`{"value":"no_need","label":"No need","label_ar":"لا حاجة"}]}`
	platformDDRoleOptions = `{"options":[` +
		`{"value":"primary","label":"Primary","label_ar":"رئيسي"},` +
		`{"value":"supporting","label":"Supporting","label_ar":"مساند"}]}`
)

type platformDDField struct {
	key, label, labelAr string
	kind, provenance    string
	required, rule      string
	config              string
	formula, recompute  string
	help, helpAr        string
	atStates            []string
	keepLabel           bool
}

type platformDDNames struct {
	workflow    string
	states      map[string]string
	transitions map[string]string
}

type platformDDType struct {
	key          string
	name, nameAr string
	workflow     platformWorkflowSpec
	arabic       platformDDNames
	open         []string
	fields       []platformDDField
	drop         []string
	capabilities string
}

var platformDDDirective = platformDDType{
	key: platformDirectiveTypeKey, name: "Decision / Directive", nameAr: "القرارات والتوجيهات",
	workflow: platformWorkflowSpec{
		typeKey: platformDirectiveTypeKey, name: "EO Decision / Directive lifecycle",
		states: []platformStateSpec{
			{code: "draft", name: "Draft", stateType: platformStateInitial,
				why: "Status 01, set at 1.4: the record is registered and routed."},
			{code: "send_to_plan_adding", name: "Send to Plan Adding", stateType: platformStateNormal,
				why: "Status 02, set at 3.1: the Office asks the entity to build a plan."},
			{code: "send_to_approve_plan", name: "Send to Approve the Plan", stateType: platformStateNormal,
				why: "Status 03, set at 3.3: the plan is submitted to the Office."},
			{code: "plan_approved", name: "Plan Approved", stateType: platformStateNormal,
				why: "Status 04, set at 3.4: the Office approved the plan."},
			{code: "plan_rejected", name: "Plan Rejected", stateType: platformStateNormal,
				why: "Status 05, set at Q2: the plan goes back to the entity."},
			{code: "active", name: "Active", stateType: platformStateNormal,
				why: "Status 06, set at 4.1: the work runs."},
			{code: "obstacles", name: "Obstacles or Setback", stateType: platformStateNormal,
				why: "Status 07, set at 5.2: an obstacle is open."},
			{code: "completed", name: "Completed / Request for Closure", stateType: platformStateNormal,
				why: "Status 08, set at 6.1: the outcome and evidence are submitted."},
			{code: "closure_rejected", name: "Closure Rejected", stateType: platformStateNormal,
				why: "Status 09, set at Q4: the evidence did not satisfy the Office."},
			{code: "closed", name: "Closed", stateType: platformStateTerminal,
				why: "Status 10, set at 6.3: closed and archived."},
		},
		transitions: []platformTransitionSpec{
			{code: "send_for_plan", name: "Send for plan preparation", from: "draft", to: "send_to_plan_adding",
				why: "3.1: Plan field is Plan."},
			{code: "activate", name: "Assign directly", from: "draft", to: "active",
				why: "Q1 no: a directive, or a decision whose Plan field is No need."},
			{code: "submit_plan", name: "Submit plan for approval", from: "send_to_plan_adding", to: "send_to_approve_plan",
				why: "3.3: the plan goes back to the Office."},
			{code: "approve_plan", name: "Approve the plan", from: "send_to_approve_plan", to: "plan_approved",
				why: "3.4: needs an approved Decision Plan."},
			{code: "reject_plan", name: "Reject the plan", from: "send_to_approve_plan", to: "plan_rejected",
				why: "Q2: the plan is incomplete.", requireComment: true},
			{code: "resubmit_plan", name: "Resubmit the plan", from: "plan_rejected", to: "send_to_approve_plan",
				why: "3.2 again: the entity finishes the plan."},
			{code: "start_execution", name: "Start execution", from: "plan_approved", to: "active",
				why: "4.1: tasks and delegates are assigned."},
			{code: "report_obstacle", name: "Report an obstacle", from: "active", to: "obstacles",
				why: "5.2: an obstacle is reported."},
			{code: "resume", name: "Resume", from: "obstacles", to: "active",
				why: "5.4: the Office acted on the obstacle.", requireComment: true},
			{code: "request_closure", name: "Request closure", from: "active", to: "completed",
				why: "6.1: outcome, completion date, deliverables and evidence are submitted."},
			{code: "reject_closure", name: "Reject closure", from: "completed", to: "closure_rejected",
				why: "Q4: the evidence does not satisfy the Office.", requireComment: true},
			{code: "rework", name: "Resume work", from: "closure_rejected", to: "active",
				why: "Q4 back to 4.2."},
			{code: "close", name: "Close", from: "completed", to: "closed",
				why: "6.3: the Office closes it after reviewing the evidence.", requireComment: true},
		},
	},
	arabic: platformDDNames{
		workflow: "دورة حياة القرارات والتوجيهات",
		states: map[string]string{
			"draft":                "مسودة",
			"send_to_plan_adding":  "إرسال لإعداد الخطة",
			"send_to_approve_plan": "إرسال لاعتماد الخطة",
			"plan_approved":        "تم اعتماد الخطة",
			"plan_rejected":        "تم رفض الخطة",
			"active":               "جاري",
			"obstacles":            "متعثر",
			"completed":            "مكتمل / طلب اغلاق",
			"closure_rejected":     "تم رفض الإغلاق",
			"closed":               "مغلقة",
		},
		transitions: map[string]string{
			"send_for_plan":   "إرسال لإعداد الخطة",
			"activate":        "إسناد مباشر",
			"submit_plan":     "تقديم الخطة للاعتماد",
			"approve_plan":    "اعتماد الخطة",
			"reject_plan":     "رفض الخطة",
			"resubmit_plan":   "إعادة تقديم الخطة",
			"start_execution": "بدء التنفيذ",
			"report_obstacle": "الإبلاغ عن معوق",
			"resume":          "استئناف",
			"request_closure": "طلب الإغلاق",
			"reject_closure":  "رفض الإغلاق",
			"rework":          "استئناف العمل",
			"close":           "إغلاق",
		},
	},
	open: []string{"submit_plan", "resubmit_plan", "report_obstacle", "request_closure", "rework"},
	fields: []platformDDField{
		{key: "record_kind", label: "Record Type", labelAr: "نوع السجل",
			kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways, config: platformDDRecordKindOptions},
		{key: "previous_record", label: "Link to Previous Decision/Directive", labelAr: "ربط بقرار أو توجيه سابق",
			kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever, config: `{"target_type_key":"` + platformDirectiveTypeKey + `"}`},
		{key: "description", label: "Decision/Directive Description", labelAr: "وصف القرار أو التوجيه",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "directive_origin", label: "Decision/Directive Source", labelAr: "مصدر القرار أو التوجيه",
			kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways, config: platformDDSourceOptions},
		{key: "origin_date", label: "Decision Date", labelAr: "تاريخ القرار",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "owning_body_id", label: "Organizational Unit Name", labelAr: "اسم الوحدة التنظيمية",
			kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "org_unit_manager", label: "Organizational Unit Manager Name", labelAr: "اسم مدير الوحدة التنظيمية",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
		{key: "priority", label: "Priority", labelAr: "الأولوية",
			kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways, config: platformDDPriorityOptions},
		{key: "due_date", label: "Due Date", labelAr: "تاريخ الاستحقاق",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "sensitivity", label: "Confidentiality Level", labelAr: "مستوى السرية",
			kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "plan_required", label: "Plan", labelAr: "الخطة",
			kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredConditional,
			rule: `record_kind == "decision"`, config: platformDDPlanOptions},
		{key: "assigned_user_id", label: "Delegated To", labelAr: "مفوض إلى",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "completion_rate", label: "Completion %", labelAr: "نسبة الإنجاز",
			kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever,
			formula:   "children_" + platformAssignmentTypeKey + "_avg_completion_rate",
			recompute: `[{"scope":"child","type":"` + platformAssignmentTypeKey + `","field":"completion_rate","aggregates":["avg"]}]`},
		{key: "implementation_outcome", label: "Decision Implementation Outcome", labelAr: "نتيجة تنفيذ القرار",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, atStates: []string{"completed"}},
		{key: "actual_completion_date", label: "Actual Completion Date", labelAr: "تاريخ الإنجاز الفعلي",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, atStates: []string{"completed"}},
		{key: "final_deliverables", label: "Final Deliverables", labelAr: "المخرجات النهائية",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, atStates: []string{"completed"}},
		{key: "completion_evidence", label: "Completion Evidence", labelAr: "أدلة الإنجاز",
			kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "closure_notes", label: "Closure Notes", labelAr: "ملاحظات الإغلاق",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
	},
	drop: []string{"origin_record", "decision_reference", "directive_text", "required_outcome",
		"expected_deliverable", "corrective_action", "verification_notes", "responsible_officer"},
	capabilities: `[{"key":"unique_values","config":{"keys":["subject_ar","subject_en"]}},` +
		`{"key":"plan_route","config":{"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
		`"approved_states":["approved"],"plan_required_key":"plan_required","plan_required_values":["plan"],` +
		`"plan_transitions":["send_for_plan"],"direct_transitions":["activate"],` +
		`"approve_transitions":["approve_plan","start_execution"]}}]`,
}

var platformDDPlan = platformDDType{
	key: platformExecutionPlanTypeKey, name: "Decision Plan", nameAr: "خطة القرار",
	workflow: platformWorkflowSpec{
		typeKey: platformExecutionPlanTypeKey, name: "EO Decision Plan lifecycle",
		states: []platformStateSpec{
			{code: "draft", name: "Draft", stateType: platformStateInitial, why: "3.2: the entity builds the plan."},
			{code: "submitted", name: "Submitted", stateType: platformStateNormal, why: "3.3: the plan is with the Office."},
			{code: "approved", name: "Approved", stateType: platformStateNormal, why: "3.4: approved, with the approver and date recorded."},
			{code: "rejected", name: "Rejected", stateType: platformStateTerminal, why: "Q2: rejected; a new version is built and this one drives nothing."},
			{code: "closed", name: "Closed", stateType: platformStateTerminal, why: "The plan is finished."},
		},
		transitions: []platformTransitionSpec{
			{code: "submit", name: "Submit for approval", from: "draft", to: "submitted", why: "3.3."},
			{code: "approve", name: "Approve the plan", from: "submitted", to: "approved", why: "3.4."},
			{code: "reject", name: "Reject the plan", from: "submitted", to: "rejected", why: "Q2.", requireComment: true},
			{code: "close", name: "Close", from: "approved", to: "closed", why: "The plan's work is done.", requireComment: true},
		},
	},
	arabic: platformDDNames{
		workflow: "دورة حياة خطة القرار",
		states: map[string]string{
			"draft": "مسودة", "submitted": "مقدمة للاعتماد", "approved": "معتمدة", "rejected": "مرفوضة", "closed": "مغلقة",
		},
		transitions: map[string]string{
			"submit": "تقديم للاعتماد", "approve": "اعتماد الخطة", "reject": "رفض الخطة", "close": "إغلاق",
		},
	},
	open: []string{"submit"},
	fields: []platformDDField{
		{key: "plan_name", label: "Plan Name", labelAr: "اسم الخطة",
			kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "plan_summary", label: "Plan Description", labelAr: "وصف الخطة",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "plan_owner", label: "Plan Preparation Owner", labelAr: "مسؤول إعداد الخطة",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "plan_start", label: "Plan Preparation Start Date", labelAr: "تاريخ بدء إعداد الخطة",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "plan_submission_date", label: "Expected Plan Submission Date", labelAr: "التاريخ المتوقع لتقديم الخطة",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "key_deliverables", label: "Key Deliverables", labelAr: "المخرجات الرئيسية",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "targets", label: "Targets", labelAr: "المستهدفات",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "monitoring_indicators", label: "Monitoring Indicators", labelAr: "مؤشرات المتابعة",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "key_risks", label: "Key Risks", labelAr: "المخاطر الرئيسية",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "approved_by", label: "Plan Approved By", labelAr: "معتمد الخطة",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, atStates: []string{"approved"}},
		{key: "approval_date", label: "Plan Approval Date", labelAr: "تاريخ اعتماد الخطة",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, atStates: []string{"approved"}},
		{key: "supersedes", label: "Supersedes", labelAr: "تحل محل",
			kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
			config: `{"target_type_key":"` + platformExecutionPlanTypeKey + `"}`},
		{key: "due_date", label: "Due Date", labelAr: "تاريخ الاستحقاق",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
			help: "The expected plan submission date.", helpAr: "التاريخ المتوقع لتقديم الخطة."},
	},
	drop:         []string{"plan_end", "total_weeks"},
	capabilities: `[]`,
}

var platformDDAssignment = platformDDType{
	key: platformAssignmentTypeKey, name: "Assignment", nameAr: "التكليف",
	workflow: platformWorkflowSpec{
		typeKey: platformAssignmentTypeKey, name: "EO Assignment lifecycle",
		states: []platformStateSpec{
			{code: "assigned", name: "Assigned", stateType: platformStateInitial, why: "2.2: opened for the body."},
			{code: "active", name: "Active", stateType: platformStateNormal, why: "2.3 and 4.1: receipt confirmed and the work runs."},
			{code: "obstacles", name: "Obstacles", stateType: platformStateNormal, why: "5.2: an obstacle is open on this assignment."},
			{code: "completed", name: "Completed", stateType: platformStateNormal, why: "6.1: the body submits its evidence."},
			{code: "verified", name: "Verified", stateType: platformStateTerminal, why: "6.2: the Office verifies this assignment."},
		},
		transitions: []platformTransitionSpec{
			{code: "activate", name: "Confirm receipt and start", from: "assigned", to: "active",
				why: "2.3 and rule D: no assignment goes Active before the plan is approved."},
			{code: "report_obstacle", name: "Report an obstacle", from: "active", to: "obstacles", why: "5.2."},
			{code: "resume", name: "Resume", from: "obstacles", to: "active", why: "5.4.", requireComment: true},
			{code: "complete", name: "Mark completed", from: "active", to: "completed", why: "6.1."},
			{code: "reject", name: "Reject and reopen", from: "completed", to: "active", why: "Rule E: only the failing assignment reopens.", requireComment: true},
			{code: "verify", name: "Verify", from: "completed", to: "verified", why: "6.2.", requireComment: true},
		},
	},
	arabic: platformDDNames{
		workflow: "دورة حياة التكليف",
		states: map[string]string{
			"assigned": "مسند", "active": "جاري", "obstacles": "متعثر", "completed": "مكتمل", "verified": "تم التحقق",
		},
		transitions: map[string]string{
			"activate": "تأكيد الاستلام والبدء", "report_obstacle": "الإبلاغ عن معوق", "resume": "استئناف",
			"complete": "تحديد كمكتمل", "reject": "رفض وإعادة فتح", "verify": "تحقق",
		},
	},
	open: []string{"activate", "report_obstacle", "complete"},
	fields: []platformDDField{
		{key: "assigned_body", label: "Assigned Body", labelAr: "الجهة المكلفة",
			kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "role", label: "Role", labelAr: "الدور",
			kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways, config: platformDDRoleOptions},
		{key: "supporting_user", label: "Supporting User", labelAr: "المستخدم المساند",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
		{key: "start_date", label: "Planned Start Date", labelAr: "تاريخ البدء المخطط",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "due_date", label: "Due Date", labelAr: "تاريخ الاستحقاق",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
			help: "Defaults to the decision's due date and cannot be later.", helpAr: "يساوي تاريخ استحقاق القرار افتراضياً ولا يتجاوزه."},
		{key: "scope", label: "Assignment Notes", labelAr: "ملاحظات التكليف",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "assignment_owner", label: "Point of Contact", labelAr: "منسق الجهة",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, atStates: []string{"active"}},
		{key: "receipt_date", label: "Receipt Confirmation Date", labelAr: "تاريخ تأكيد الاستلام",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, atStates: []string{"active"}},
		{key: "receipt_notes", label: "Receipt Notes", labelAr: "ملاحظات الاستلام",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "completion_rate", label: "Completion %", labelAr: "نسبة الإنجاز",
			kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever,
			formula:   "children_" + platformTaskTypeKey + "_avg_completion_rate",
			recompute: `[{"scope":"child","type":"` + platformTaskTypeKey + `","field":"completion_rate","aggregates":["avg"]}]`},
		{key: "evidence", label: "Evidence", labelAr: "الأدلة",
			kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "verified_by", label: "Verified by", labelAr: "تم التحقق بواسطة",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, atStates: []string{"verified"}},
		{key: "verified_on", label: "Verified on", labelAr: "تاريخ التحقق",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, atStates: []string{"verified"}},
	},
	drop: []string{"from_stage", "evidence_note"},
	capabilities: `[{"key":"plan_gate","config":{"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
		`"approved_states":["approved"],"plan_required_key":"plan_required","plan_required_values":["plan"],` +
		`"gate_transitions":["activate"]}}]`,
}

var platformDDObstacle = platformDDType{
	key: platformObstacleTypeKey, name: "Obstacle", nameAr: "المعوق",
	workflow: platformWorkflowSpec{
		typeKey: platformObstacleTypeKey, name: "EO Obstacle lifecycle",
		states: []platformStateSpec{
			{code: "open", name: "Open", stateType: platformStateInitial, why: "5.2: reason, impact, support needed and evidence."},
			{code: "action_proposed", name: "Corrective action proposed", stateType: platformStateNormal, why: "5.3: the body proposes the fix."},
			{code: "actioned", name: "Actioned", stateType: platformStateNormal, why: "5.4: the Office acts on it."},
			{code: "closed", name: "Closed", stateType: platformStateTerminal, why: "The obstacle cannot close without an Office action."},
		},
		transitions: []platformTransitionSpec{
			{code: "propose_action", name: "Propose corrective action", from: "open", to: "action_proposed", why: "5.3."},
			{code: "take_action", name: "Take an action", from: "action_proposed", to: "actioned", why: "5.4."},
			{code: "take_action", name: "Take an action", from: "open", to: "actioned", why: "5.4: the Office may act before a proposal."},
			{code: "close", name: "Close", from: "actioned", to: "closed", why: "The Office's action closes the obstacle.", requireComment: true},
		},
	},
	arabic: platformDDNames{
		workflow: "دورة حياة المعوق",
		states: map[string]string{
			"open": "مفتوح", "action_proposed": "تم اقتراح إجراء تصحيحي", "actioned": "تم اتخاذ إجراء", "closed": "مغلق",
		},
		transitions: map[string]string{
			"propose_action": "اقتراح إجراء تصحيحي", "take_action": "اتخاذ إجراء", "close": "إغلاق",
		},
	},
	open: []string{"propose_action"},
	fields: []platformDDField{
		{key: "obstacles_exist", label: "Obstacles Exists", labelAr: "وجود معوقات",
			kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "delay_reason", label: "Reason for Delay / Setback", labelAr: "سبب التأخير أو التعثر",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "blocker_impact", label: "Blocker Impact", labelAr: "أثر المعوق",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		{key: "corrective_action", label: "Corrective Action", labelAr: "الإجراء التصحيحي",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, atStates: []string{"action_proposed"}},
		{key: "support_department", label: "Required Support Department", labelAr: "الجهة المطلوب دعمها",
			kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "support_user", label: "Required Support User", labelAr: "المستخدم المطلوب دعمه",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "blocker_evidence", label: "Blocker Attachments / Evidence", labelAr: "مرفقات وأدلة المعوق",
			kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "obstacle_notes", label: "Additional Notes", labelAr: "ملاحظات إضافية",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		{key: "office_action", label: "Office action", labelAr: "إجراء المكتب",
			kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, atStates: []string{"actioned"}},
		{key: "actioned_by", label: "Actioned by", labelAr: "اتخذ الإجراء",
			kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, atStates: []string{"actioned"}},
		{key: "actioned_on", label: "Actioned on", labelAr: "تاريخ الإجراء",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, atStates: []string{"actioned"}},
	},
	capabilities: `[]`,
}

var platformDDTaskFields = []platformDDField{
	{key: "task_text", label: "Process description", labelAr: "وصف الإجراء",
		kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
	{key: "sequence", label: "Sequence", labelAr: "التسلسل",
		kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
	{key: "parent_plan", label: "Parent plan", labelAr: "الخطة",
		kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		config: `{"target_type_key":"` + platformExecutionPlanTypeKey + `"}`},
	{key: "responsible_party", label: "Responsible Party", labelAr: "الجهة المسؤولة",
		kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever,
		formula:   "ancestor_" + platformAssignmentTypeKey + "_assigned_body",
		recompute: `[{"scope":"ancestor","type":"` + platformAssignmentTypeKey + `","field":"assigned_body"}]`},
	{key: "time_standard_days", label: "Time Standard (days)", labelAr: "المعيار الزمني (أيام)",
		kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
	{key: "planned_percent", label: "Planned %", labelAr: "النسبة المخططة",
		kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
	{key: "completion_rate", label: "Actual %", labelAr: "النسبة الفعلية",
		kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
	{key: "owner", label: "Assigned to", labelAr: "مسند إلى",
		kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
}

var platformDDInheritedOptionKeys = map[string]string{
	"priority":         platformDDPriorityOptions,
	"directive_origin": platformDDSourceOptions,
}

func seedPlatformDirDrfWhenEnabled(db *gorm.DB, enabled bool) {
	if !enabled {
		return
	}
	var dir int64
	if err := db.Model(&models.PlatformRecordType{}).Where("key = ?", platformDirectiveTypeKey).Count(&dir).Error; err != nil {
		log.Printf("EO DIR/DRF seed: could not check for %q: %v", platformDirectiveTypeKey, err)
		return
	}
	if dir == 0 {
		return
	}
	for _, step := range platformDirDrfSteps {
		if !platformApplyDirDrfStep(db, step) {
			return
		}
	}
}

func platformApplyDirDrfStep(db *gorm.DB, step platformDirDrfStep) bool {
	var done int64
	if err := db.Model(&models.PlatformSeedStep{}).Where("key = ?", step.key).Count(&done).Error; err != nil {
		log.Printf("EO DIR/DRF seed %q: could not check whether it is applied: %v", step.key, err)
		return false
	}
	if done > 0 {
		return true
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := step.run(tx); err != nil {
			return err
		}
		return tx.Create(&models.PlatformSeedStep{Key: step.key}).Error
	})
	if err != nil {
		log.Printf("EO DIR/DRF seed %q FAILED and was rolled back: %v", step.key, err)
		return false
	}
	log.Printf("EO DIR/DRF seed: %s", step.done)
	return true
}

func platformSeedDirDrf(tx *gorm.DB) error {
	roles, err := platformPilotTransitionRoles(tx)
	if err != nil {
		return err
	}
	base, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}

	var obstacles int64
	if err := tx.Model(&models.PlatformRecordType{}).Where("key = ?", platformObstacleTypeKey).Count(&obstacles).Error; err != nil {
		return fmt.Errorf("check record type %q: %w", platformObstacleTypeKey, err)
	}
	if obstacles == 0 {
		spec := platformPilotTypeSpec{
			key: platformObstacleTypeKey, name: platformDDObstacle.name, icon: "alert-triangle",
			mode: models.PlatformReferenceModeOwn, prefix: "OBS", pattern: "OBS-YYYY-NNNNN",
		}
		if err := platformSeedPilotTypes(tx, []platformPilotTypeSpec{spec}, base, baseFields); err != nil {
			return err
		}
	}

	for _, spec := range []platformDDType{platformDDDirective, platformDDPlan, platformDDAssignment, platformDDObstacle} {
		if err := platformDDApplyType(tx, spec, baseFields, roles); err != nil {
			return fmt.Errorf("record type %q: %w", spec.key, err)
		}
	}

	task, err := platformDDTypeByKey(tx, platformTaskTypeKey)
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, task.ID, platformDDTaskFields, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformTaskTypeKey, err)
	}
	if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", task.ID).
		Update("capabilities", datatypes.JSON(`[]`)).Error; err != nil {
		return fmt.Errorf("clear the capabilities of %q: %w", platformTaskTypeKey, err)
	}
	if err := platformMarkCapabilitiesConfigured(tx, platformTaskTypeKey); err != nil {
		return err
	}

	for _, key := range []string{platformExecutionPlanTypeKey, platformAssignmentTypeKey, platformTaskTypeKey} {
		if err := platformDDInheritedOptions(tx, key); err != nil {
			return err
		}
	}

	if err := platformDDRetireTypes(tx, platformStageTypeKey); err != nil {
		return err
	}

	if err := platformDDLinkTypes(tx); err != nil {
		return err
	}
	if err := platformSeedTypePermissions(tx); err != nil {
		return err
	}
	return platformDDGrants(tx)
}

func platformDDRetireDrafting(tx *gorm.DB) error {
	return platformDDRetireTypes(tx, platformDDRetiredDraftingTypes...)
}

func platformDDRetireTypes(tx *gorm.DB, keys ...string) error {
	if err := tx.Model(&models.PlatformRecordType{}).Where("key IN ?", keys).
		Update("is_active", false).Error; err != nil {
		return fmt.Errorf("retire record types %v: %w", keys, err)
	}
	return nil
}

func platformDDTypeByKey(tx *gorm.DB, key string) (models.PlatformRecordType, error) {
	var t models.PlatformRecordType
	if err := tx.Where("key = ?", key).Limit(1).Find(&t).Error; err != nil {
		return t, fmt.Errorf("read record type %q: %w", key, err)
	}
	if t.ID == uuid.Nil {
		return t, fmt.Errorf("record type %q is not seeded", key)
	}
	return t, nil
}

func platformDDApplyType(tx *gorm.DB, spec platformDDType, baseFields []models.PlatformFieldDef, roles []models.Role) error {
	t, err := platformDDTypeByKey(tx, spec.key)
	if err != nil {
		return err
	}
	if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", t.ID).Updates(map[string]any{
		"name": spec.name, "name_ar": spec.nameAr, "capabilities": datatypes.JSON(spec.capabilities),
	}).Error; err != nil {
		return fmt.Errorf("rename and configure: %w", err)
	}
	if err := platformMarkCapabilitiesConfigured(tx, spec.key); err != nil {
		return err
	}
	states, err := platformDDReplaceWorkflow(tx, spec, roles)
	if err != nil {
		return err
	}
	if len(spec.drop) > 0 {
		if err := tx.Where("record_type_id = ? AND key IN ?", t.ID, spec.drop).Delete(&models.PlatformFieldDef{}).Error; err != nil {
			return fmt.Errorf("remove fields %v: %w", spec.drop, err)
		}
	}
	return platformDDApplyFields(tx, t.ID, spec.fields, states, baseFields)
}

func platformDDReplaceWorkflow(tx *gorm.DB, spec platformDDType, roles []models.Role) (map[string]uuid.UUID, error) {
	code := platformWorkflowCode(spec.key)
	var old models.Workflow
	if err := tx.Where("code = ?", code).Limit(1).Find(&old).Error; err != nil {
		return nil, fmt.Errorf("read workflow %q: %w", code, err)
	}
	if old.ID != uuid.Nil {
		if err := tx.Model(&models.Workflow{}).Where("id = ?", old.ID).Updates(map[string]any{
			"code":      code + platformRetiredWorkflowSuffix,
			"name":      platformTruncate(old.Name+" (retired)", 100),
			"is_active": false,
		}).Error; err != nil {
			return nil, fmt.Errorf("retire workflow %q: %w", code, err)
		}
	}
	if err := platformSeedOnePilotWorkflow(tx, spec.workflow, roles, nil); err != nil {
		return nil, fmt.Errorf("workflow %q: %w", code, err)
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", code).Limit(1).Find(&wf).Error; err != nil {
		return nil, fmt.Errorf("read workflow %q: %w", code, err)
	}
	if err := tx.Model(&models.Workflow{}).Where("id = ?", wf.ID).Updates(map[string]any{
		"name_ar":     spec.arabic.workflow,
		"description": "From the client's CFF EO-DIR/DRF, Directives and Decisions (December 2026).",
	}).Error; err != nil {
		return nil, fmt.Errorf("describe workflow %q: %w", code, err)
	}

	var states []models.WorkflowState
	if err := tx.Where("workflow_id = ?", wf.ID).Find(&states).Error; err != nil {
		return nil, fmt.Errorf("read states of %q: %w", code, err)
	}
	ids := make(map[string]uuid.UUID, len(states))
	why := map[string]string{}
	for _, st := range spec.workflow.states {
		why[st.code] = st.why
	}
	for _, st := range states {
		ids[st.Code] = st.ID
		if err := tx.Model(&models.WorkflowState{}).Where("id = ?", st.ID).Updates(map[string]any{
			"name_ar":               spec.arabic.states[st.Code],
			"description":           platformTruncate(why[st.Code], 500),
			"description_ar":        platformTruncate(why[st.Code], 500),
			"platform_client_unconfirmed": false,
		}).Error; err != nil {
			return nil, fmt.Errorf("name state %q: %w", st.Code, err)
		}
	}

	var transitions []models.WorkflowTransition
	if err := tx.Where("workflow_id = ?", wf.ID).Find(&transitions).Error; err != nil {
		return nil, fmt.Errorf("read transitions of %q: %w", code, err)
	}
	for i := range transitions {
		tr := &transitions[i]
		if ar := spec.arabic.transitions[tr.Code]; ar != "" {
			if err := tx.Model(&models.WorkflowTransition{}).Where("id = ?", tr.ID).Update("name_ar", ar).Error; err != nil {
				return nil, fmt.Errorf("name transition %q: %w", tr.Code, err)
			}
		}
		for _, open := range spec.open {
			if tr.Code == open {
				if err := tx.Model(tr).Association("AllowedRoles").Clear(); err != nil {
					return nil, fmt.Errorf("open transition %q to the assignee: %w", tr.Code, err)
				}
			}
		}
	}
	return ids, nil
}

func platformDDApplyFields(tx *gorm.DB, typeID uuid.UUID, fields []platformDDField, states map[string]uuid.UUID, baseFields []models.PlatformFieldDef) error {
	for i, f := range fields {
		required := f.required
		atStates := datatypes.JSON(`[]`)
		if len(f.atStates) > 0 {
			ids := make([]uuid.UUID, 0, len(f.atStates))
			for _, code := range f.atStates {
				id, ok := states[code]
				if !ok {
					return fmt.Errorf("field %q is required at state %q, which the workflow does not declare", f.key, code)
				}
				ids = append(ids, id)
			}
			raw, err := json.Marshal(ids)
			if err != nil {
				return err
			}
			atStates = datatypes.JSON(raw)
			required = models.PlatformRequiredAtState
		}
		if (required == models.PlatformRequiredConditional) != (strings.TrimSpace(f.rule) != "") {
			return fmt.Errorf("field %q: a conditional needs a rule and a rule needs a conditional", f.key)
		}
		if (f.provenance == models.PlatformProvenanceDerived) != (strings.TrimSpace(f.formula) != "") {
			return fmt.Errorf("field %q: a derived field needs a formula and a formula needs a derived field", f.key)
		}
		recompute := f.recompute
		if recompute == "" {
			recompute = `[]`
		}
		updates := map[string]any{
			"label":                 f.label,
			"label_ar":              f.labelAr,
			"kind":                  f.kind,
			"provenance":            f.provenance,
			"required_mode":         required,
			"required_rule":         f.rule,
			"required_at_state_ids": atStates,
			"formula":               f.formula,
			"recompute_on":          datatypes.JSON(recompute),
			"sort_order":            100 + i,
			"help_text":             f.help,
			"help_text_ar":          f.helpAr,
			"ar_untranslated":       true,
		}
		if f.config != "" {
			updates["config"] = datatypes.JSON(f.config)
		}

		var existing models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", typeID, f.key).Limit(1).Find(&existing).Error; err != nil {
			return fmt.Errorf("read field %q: %w", f.key, err)
		}
		if existing.ID != uuid.Nil {
			if err := tx.Model(&models.PlatformFieldDef{}).Where("id = ?", existing.ID).Updates(updates).Error; err != nil {
				return fmt.Errorf("update field %q: %w", f.key, err)
			}
			continue
		}
		def := models.PlatformFieldDef{ID: uuid.New(), RecordTypeID: typeID, Key: f.key, Kind: f.kind, Config: datatypes.JSON(`{}`)}
		if src, ok := platformFindFieldDef(baseFields, f.key); ok {
			def.Config = src.Config
			def.IsIndexed = src.IsIndexed
		}
		if f.config != "" {
			def.Config = datatypes.JSON(f.config)
		}
		def.Label, def.LabelAr = f.label, f.labelAr
		if err := tx.Create(&def).Error; err != nil {
			return fmt.Errorf("create field %q: %w", f.key, err)
		}
		if err := tx.Model(&models.PlatformFieldDef{}).Where("id = ?", def.ID).Updates(updates).Error; err != nil {
			return fmt.Errorf("configure field %q: %w", f.key, err)
		}
	}
	return nil
}

func platformDDInheritedOptions(tx *gorm.DB, typeKey string) error {
	t, err := platformDDTypeByKey(tx, typeKey)
	if err != nil {
		return err
	}
	for key, cfg := range platformDDInheritedOptionKeys {
		if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", t.ID, key).
			Update("config", datatypes.JSON(cfg)).Error; err != nil {
			return fmt.Errorf("refresh the options of %s.%s: %w", typeKey, key, err)
		}
	}
	return nil
}

func platformDDLinkTypes(tx *gorm.DB) error {
	dir, err := platformDDTypeByKey(tx, platformDirectiveTypeKey)
	if err != nil {
		return err
	}
	asg, err := platformDDTypeByKey(tx, platformAssignmentTypeKey)
	if err != nil {
		return err
	}
	obs, err := platformDDTypeByKey(tx, platformObstacleTypeKey)
	if err != nil {
		return err
	}
	target, err := json.Marshal([]string{dir.ID.String()})
	if err != nil {
		return err
	}
	if err := tx.Model(&models.PlatformLinkType{}).Where("key = ?", platformAssignmentLinkKey).Updates(map[string]any{
		"target_type_ids": datatypes.JSON(target),
		"label":           "Parent decision or directive",
		"label_ar":        "القرار أو التوجيه",
	}).Error; err != nil {
		return fmt.Errorf("point %q at the decision: %w", platformAssignmentLinkKey, err)
	}

	var n int64
	if err := tx.Model(&models.PlatformLinkType{}).Where("key = ?", platformObstacleLinkKey).Count(&n).Error; err != nil {
		return fmt.Errorf("check link type %q: %w", platformObstacleLinkKey, err)
	}
	if n > 0 {
		return nil
	}
	lt, err := platformLinkTypeRow(platformLinkTypeSpec{
		key: platformObstacleLinkKey, label: "Blocked assignment or decision",
		childTypeKey: platformObstacleTypeKey, parentTypeKeys: []string{platformAssignmentTypeKey, platformDirectiveTypeKey},
		cardinality: models.PlatformCardinalityOne, blocksClosure: true,
	}, map[string]uuid.UUID{platformObstacleTypeKey: obs.ID, platformAssignmentTypeKey: asg.ID, platformDirectiveTypeKey: dir.ID})
	if err != nil {
		return err
	}
	lt.LabelAr = "التكليف أو القرار المتعثر"
	if err := tx.Create(&lt).Error; err != nil {
		return fmt.Errorf("create link type %q: %w", platformObstacleLinkKey, err)
	}
	return nil
}

var platformDDRoleGrants = []struct {
	role  string
	codes []string
}{
	{"department_user", []string{
		"platform:create",
		models.PlatformTypePermissionCode(platformObstacleTypeKey, models.PlatformTypePermissionView),
		models.PlatformTypePermissionCode(platformObstacleTypeKey, models.PlatformTypePermissionCreate),
		models.PlatformTypePermissionCode(platformObstacleTypeKey, models.PlatformTypePermissionUpdate),
		models.PlatformTypePermissionCode(platformExecutionPlanTypeKey, models.PlatformTypePermissionView),
		models.PlatformTypePermissionCode(platformExecutionPlanTypeKey, models.PlatformTypePermissionCreate),
		models.PlatformTypePermissionCode(platformExecutionPlanTypeKey, models.PlatformTypePermissionUpdate),
		models.PlatformTypePermissionCode(platformTaskTypeKey, models.PlatformTypePermissionCreate),
		models.PlatformTypePermissionCode(platformDirectiveTypeKey, models.PlatformTypePermissionView),
	}},
	{"escalation_manager", []string{
		models.PlatformTypePermissionCode(platformObstacleTypeKey, models.PlatformTypePermissionView),
		models.PlatformTypePermissionCode(platformObstacleTypeKey, models.PlatformTypePermissionUpdate),
	}},
	{"head_of_office", []string{
		models.PlatformTypePermissionCode(platformObstacleTypeKey, models.PlatformTypePermissionView),
	}},
}

func platformDDGrants(tx *gorm.DB) error {
	for _, g := range platformDDRoleGrants {
		var role models.Role
		if err := tx.Where("code = ?", g.role).Limit(1).Find(&role).Error; err != nil {
			return fmt.Errorf("read role %q: %w", g.role, err)
		}
		if role.ID == uuid.Nil {
			log.Printf("EO DIR/DRF seed: role %q not found; its grants were skipped", g.role)
			continue
		}
		var perms []models.Permission
		if err := tx.Where("code IN ?", g.codes).Find(&perms).Error; err != nil {
			return fmt.Errorf("read permissions for %q: %w", g.role, err)
		}
		if len(perms) == 0 {
			continue
		}
		if err := tx.Model(&role).Association("Permissions").Append(perms); err != nil {
			return fmt.Errorf("grant permissions to %q: %w", g.role, err)
		}
	}
	return nil
}

const (
	platformDDDirectiveRollup = `{"key":"status_rollup","config":{` +
		`"obstacle_type_key":"` + platformObstacleTypeKey + `","obstacle_via":["` + platformAssignmentTypeKey + `"],` +
		`"obstacle_transition":"report_obstacle","resume_transition":"resume",` +
		`"work_type_key":"` + platformAssignmentTypeKey + `","start_transitions":["start_execution","activate"],"start_states":["active"],` +
		`"done_transition":"request_closure","done_states":["completed","verified"],` +
		`"reopen_transition":"reject_closure","reopen_states":["completed"],"child_reopen_transition":"reject",` +
		`"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
		`"plan_transitions":{"submitted":["submit_plan","resubmit_plan"],"approved":["approve_plan"],"rejected":["reject_plan"]}}}`
	platformDDAssignmentRollup = `{"key":"status_rollup","config":{` +
		`"obstacle_type_key":"` + platformObstacleTypeKey + `","obstacle_transition":"report_obstacle","resume_transition":"resume"}}`
	platformDDPlanVersion = `[{"key":"plan_version","config":{"plan_type_key":"` + platformExecutionPlanTypeKey + `","redo_states":["rejected"]}}]`
)

var platformDDPlanVersionFields = []platformDDField{
	{key: "version", label: "Version", labelAr: "الإصدار",
		kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
		help: "Increments each time a rejected plan is redone.", helpAr: "يزداد في كل مرة تُعاد فيها خطة مرفوضة."},
	{key: "is_active", label: "Is active", labelAr: "نشطة",
		kind: models.PlatformKindYesNo, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
		help: "Exactly one active plan per decision; a superseded version drives nothing.", helpAr: "خطة نشطة واحدة لكل قرار؛ النسخة السابقة لا تؤثر."},
}

func platformDDAppendCapability(list, entry string) string {
	list = strings.TrimSpace(list)
	if list == "" || list == "[]" {
		return "[" + entry + "]"
	}
	return strings.TrimSuffix(list, "]") + "," + entry + "]"
}

func platformDDSetCapabilities(tx *gorm.DB, key, caps string) error {
	if err := tx.Model(&models.PlatformRecordType{}).Where("key = ?", key).
		Update("capabilities", datatypes.JSON(caps)).Error; err != nil {
		return fmt.Errorf("configure the capabilities of %q: %w", key, err)
	}
	return platformMarkCapabilitiesConfigured(tx, key)
}

func platformDDStateIDs(tx *gorm.DB, typeKey string, codes ...string) (datatypes.JSON, error) {
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(typeKey)).Limit(1).Find(&wf).Error; err != nil {
		return nil, fmt.Errorf("read workflow of %q: %w", typeKey, err)
	}
	if wf.ID == uuid.Nil {
		return nil, fmt.Errorf("record type %q has no workflow", typeKey)
	}
	var states []models.WorkflowState
	if err := tx.Where("workflow_id = ? AND code IN ?", wf.ID, codes).Find(&states).Error; err != nil {
		return nil, fmt.Errorf("read states of %q: %w", typeKey, err)
	}
	if len(states) != len(codes) {
		return nil, fmt.Errorf("workflow of %q lacks one of the states %v", typeKey, codes)
	}
	ids := make([]uuid.UUID, len(states))
	for i := range states {
		ids[i] = states[i].ID
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	return datatypes.JSON(raw), nil
}

func platformDDStatusRollup(tx *gorm.DB) error {
	if err := platformDDSetCapabilities(tx, platformDirectiveTypeKey, platformDDAppendCapability(platformDDDirective.capabilities, platformDDDirectiveRollup)); err != nil {
		return err
	}
	if err := platformDDSetCapabilities(tx, platformAssignmentTypeKey, platformDDAppendCapability(platformDDAssignment.capabilities, platformDDAssignmentRollup)); err != nil {
		return err
	}
	if err := platformDDSetCapabilities(tx, platformExecutionPlanTypeKey, platformDDPlanVersion); err != nil {
		return err
	}

	plan, err := platformDDTypeByKey(tx, platformExecutionPlanTypeKey)
	if err != nil {
		return err
	}
	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, plan.ID, platformDDPlanVersionFields, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	for i, key := range []string{"version", "is_active"} {
		if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", plan.ID, key).
			Update("sort_order", 200+i).Error; err != nil {
			return fmt.Errorf("order field %q: %w", key, err)
		}
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", plan.ID, "supersedes").
		Update("provenance", models.PlatformProvenanceAuto).Error; err != nil {
		return fmt.Errorf("make %q engine-written: %w", "supersedes", err)
	}

	obs, err := platformDDTypeByKey(tx, platformObstacleTypeKey)
	if err != nil {
		return err
	}
	ids, err := platformDDStateIDs(tx, platformObstacleTypeKey, "action_proposed", "actioned", "closed")
	if err != nil {
		return err
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", obs.ID, "corrective_action").
		Updates(map[string]any{"required_mode": models.PlatformRequiredAtState, "required_at_state_ids": ids}).Error; err != nil {
		return fmt.Errorf("require %q until the obstacle closes: %w", "corrective_action", err)
	}
	if err := platformDDInheritDecisionFields(tx, obs); err != nil {
		return err
	}

	if err := tx.Model(&models.PlatformLinkType{}).Where("key = ?", platformExecutionPlanLinkKey).
		Update("blocks_parent_closure", false).Error; err != nil {
		return fmt.Errorf("stop %q from blocking closure: %w", platformExecutionPlanLinkKey, err)
	}
	for _, fc := range platformDDTransitionFields {
		if err := platformDDDeclareFieldChanges(tx, fc.typeKey, fc.transition, fc.keys...); err != nil {
			return err
		}
	}
	return nil
}

var platformDDTransitionFields = []struct {
	typeKey, transition string
	keys                []string
}{
	{platformExecutionPlanTypeKey, "approve", []string{"approved_by", "approval_date"}},
	{platformAssignmentTypeKey, "activate", []string{"assignment_owner", "receipt_date"}},
	{platformAssignmentTypeKey, "verify", []string{"verified_by", "verified_on"}},
	{platformDirectiveTypeKey, "request_closure", []string{"implementation_outcome", "actual_completion_date", "final_deliverables"}},
	{platformObstacleTypeKey, "propose_action", []string{"corrective_action"}},
	{platformObstacleTypeKey, "take_action", []string{"corrective_action", "office_action", "actioned_by", "actioned_on"}},
}

func platformDDDeclareFieldChanges(tx *gorm.DB, typeKey, transitionCode string, keys ...string) error {
	ty, err := platformDDTypeByKey(tx, typeKey)
	if err != nil {
		return err
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(typeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", typeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", typeKey)
	}
	var transitions []models.WorkflowTransition
	if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, transitionCode).Find(&transitions).Error; err != nil {
		return fmt.Errorf("read transition %q of %q: %w", transitionCode, typeKey, err)
	}
	if len(transitions) == 0 {
		return fmt.Errorf("workflow of %q has no transition %q", typeKey, transitionCode)
	}
	for _, tr := range transitions {
		for i, key := range keys {
			var def models.PlatformFieldDef
			if err := tx.Where("record_type_id = ? AND key = ?", ty.ID, key).Limit(1).Find(&def).Error; err != nil {
				return fmt.Errorf("read field %s.%s: %w", typeKey, key, err)
			}
			if def.ID == uuid.Nil {
				if err := tx.Joins("JOIN platform_record_types rt ON rt.id = platform_field_defs.record_type_id").
					Where("rt.key = ? AND platform_field_defs.key = ?", platformBaseTypeKey, key).Limit(1).Find(&def).Error; err != nil {
					return fmt.Errorf("read field %s.%s: %w", platformBaseTypeKey, key, err)
				}
			}
			if def.ID == uuid.Nil {
				return fmt.Errorf("%s has no field %q to declare on %q", typeKey, key, transitionCode)
			}
			var n int64
			if err := tx.Model(&models.TransitionFieldChange{}).
				Where("transition_id = ? AND field_name = ?", tr.ID, key).Count(&n).Error; err != nil {
				return fmt.Errorf("check field change %q of %q: %w", key, transitionCode, err)
			}
			if n > 0 {
				continue
			}
			if err := tx.Create(&models.TransitionFieldChange{
				ID: uuid.New(), TransitionID: tr.ID, FieldName: key,
				Label: def.Label, LabelAr: def.LabelAr, SortOrder: i + 1,
			}).Error; err != nil {
				return fmt.Errorf("declare field change %q on %q: %w", key, transitionCode, err)
			}
		}
	}
	return nil
}

const (
	platformDDDirectiveManager = `{"key":"body_manager","config":{"pairs":[{"body_key":"owning_body_id","manager_key":"org_unit_manager"}]}}`
	platformDDAssignmentExtras = `{"key":"body_manager","config":{"pairs":[{"body_key":"assigned_body","manager_key":"supporting_user"}]}},` +
		`{"key":"assignment_bodies","config":{"assignment_type_key":"` + platformAssignmentTypeKey + `","decision_type_key":"` + platformDirectiveTypeKey + `",` +
		`"body_key":"assigned_body","role_key":"role","primary_value":"primary","owner_key":"owning_body_id"}}`
	platformDDTaskPlan = `[{"key":"task_plan","config":{"task_type_key":"` + platformTaskTypeKey + `","assignment_type_key":"` + platformAssignmentTypeKey + `",` +
		`"decision_type_key":"` + platformDirectiveTypeKey + `","plan_type_key":"` + platformExecutionPlanTypeKey + `","plan_key":"parent_plan",` +
		`"plan_required_key":"plan_required","plan_required_values":["plan"],"rejected_states":["rejected"]}}]`
)

func platformDDInheritDecisionFields(tx *gorm.DB, child models.PlatformRecordType) error {
	dir, err := platformDDTypeByKey(tx, platformDirectiveTypeKey)
	if err != nil {
		return err
	}
	for _, key := range []string{"priority", "sensitivity", "owning_body_id"} {
		var own models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", child.ID, key).Limit(1).Find(&own).Error; err != nil {
			return fmt.Errorf("read %s.%s: %w", child.Key, key, err)
		}
		if own.ID != uuid.Nil {
			continue
		}
		sources := []uuid.UUID{dir.ID}
		if child.ParentTypeID != nil {
			sources = append(sources, *child.ParentTypeID)
		}
		src, err := platformPlanSourceDef(tx, key, sources...)
		if err != nil {
			return err
		}
		if src.ID == uuid.Nil {
			continue
		}
		def := platformPlanDerivedFrom(child.ID, src, key)
		def.ID = uuid.New()
		def.HelpText = "Taken from the decision."
		def.HelpTextAr = "مأخوذ من القرار."
		if err := tx.Create(&def).Error; err != nil {
			return fmt.Errorf("derive %s.%s from the decision: %w", child.Key, key, err)
		}
	}
	return nil
}

func platformDDCFFFixes(tx *gorm.DB) error {
	dirCaps := platformDDAppendCapability(platformDDAppendCapability(platformDDDirective.capabilities, platformDDDirectiveRollup), platformDDDirectiveManager)
	if err := platformDDSetCapabilities(tx, platformDirectiveTypeKey, dirCaps); err != nil {
		return err
	}
	asgCaps := platformDDAppendCapability(platformDDAppendCapability(platformDDAssignment.capabilities, platformDDAssignmentRollup), platformDDAssignmentExtras)
	if err := platformDDSetCapabilities(tx, platformAssignmentTypeKey, asgCaps); err != nil {
		return err
	}
	if err := platformDDSetCapabilities(tx, platformTaskTypeKey, platformDDTaskPlan); err != nil {
		return err
	}
	task, err := platformDDTypeByKey(tx, platformTaskTypeKey)
	if err != nil {
		return err
	}
	if err := platformDDInheritDecisionFields(tx, task); err != nil {
		return err
	}
	if err := platformDDReceiptStep(tx); err != nil {
		return err
	}

	plan, err := platformDDTypeByKey(tx, platformExecutionPlanTypeKey)
	if err != nil {
		return err
	}
	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	approving := []platformDDField{{key: "approving_body", label: "Approving Entity", labelAr: "الجهة المعتمدة",
		kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "The entity that approved the plan, where it was not a person.", helpAr: "الجهة التي اعتمدت الخطة إن لم يعتمدها شخص."}}
	if err := platformDDApplyFields(tx, plan.ID, approving, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", plan.ID, "approving_body").
		Update("sort_order", 150).Error; err != nil {
		return fmt.Errorf("order field %q: %w", "approving_body", err)
	}
	return platformDDDeclareFieldChanges(tx, platformExecutionPlanTypeKey, "approve", "approving_body")
}

func platformDDReceiptStep(tx *gorm.DB) error {
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(platformAssignmentTypeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", platformAssignmentTypeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", platformAssignmentTypeKey)
	}
	received, err := platformSeedPilotState(tx, wf.ID, platformStateSpec{code: "received", name: "Received", stateType: platformStateNormal,
		why: "2.3: the body named its point of contact and accepted responsibility."}, 1, nil)
	if err != nil {
		return err
	}
	if err := tx.Model(&models.WorkflowState{}).Where("id = ?", received).Updates(map[string]any{
		"name_ar":               "تم الاستلام",
		"description":           "2.3: the body named its point of contact and accepted responsibility.",
		"description_ar":        "2.3: سمّت الجهة منسقها وقبلت المسؤولية.",
		"platform_client_unconfirmed": false,
	}).Error; err != nil {
		return fmt.Errorf("name state %q: %w", "received", err)
	}
	var states []models.WorkflowState
	if err := tx.Where("workflow_id = ?", wf.ID).Order("sort_order").Find(&states).Error; err != nil {
		return fmt.Errorf("read states of %q: %w", platformAssignmentTypeKey, err)
	}
	order := []string{"assigned", "received", "active", "obstacles", "completed", "verified"}
	ids := map[string]uuid.UUID{}
	for _, st := range states {
		ids[st.Code] = st.ID
	}
	for i, code := range order {
		if id, ok := ids[code]; ok {
			if err := tx.Model(&models.WorkflowState{}).Where("id = ?", id).Updates(map[string]any{
				"sort_order": i + 1, "position_x": 100 + i*220,
			}).Error; err != nil {
				return fmt.Errorf("order state %q: %w", code, err)
			}
		}
	}
	assigned, ok := ids["assigned"]
	if !ok {
		return fmt.Errorf("workflow of %q has no %q state", platformAssignmentTypeKey, "assigned")
	}

	if err := platformSeedPilotTransition(tx, wf.ID, platformTransitionSpec{code: "confirm_receipt", name: "Confirm receipt",
		from: "assigned", to: "received", why: "2.3: receipt is per body and comes before the plan."},
		assigned, received, 0, nil); err != nil {
		return err
	}
	if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ?", wf.ID, "confirm_receipt").
		Updates(map[string]any{"name_ar": "تأكيد الاستلام", "platform_client_unconfirmed": false,
			"description": "2.3: receipt is per body and comes before the plan.", "description_ar": "2.3: الاستلام لكل جهة ويسبق الخطة."}).Error; err != nil {
		return fmt.Errorf("name transition %q: %w", "confirm_receipt", err)
	}
	if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ? AND from_state_id = ?", wf.ID, "activate", assigned).
		Updates(map[string]any{"from_state_id": received, "name": "Start work", "name_ar": "بدء العمل",
			"description":    "4.1 and rule D: work starts once the plan is approved, or at once when none is needed.",
			"description_ar": "4.1: يبدأ العمل بعد اعتماد الخطة، أو فوراً إن لم تلزم خطة."}).Error; err != nil {
		return fmt.Errorf("move %q after receipt: %w", "activate", err)
	}

	asg, err := platformDDTypeByKey(tx, platformAssignmentTypeKey)
	if err != nil {
		return err
	}
	receivedIDs, err := platformDDStateIDs(tx, platformAssignmentTypeKey, "received")
	if err != nil {
		return err
	}
	keys := []string{"assignment_owner", "receipt_date"}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key IN ?", asg.ID, keys).
		Updates(map[string]any{"required_mode": models.PlatformRequiredAtState, "required_at_state_ids": receivedIDs}).Error; err != nil {
		return fmt.Errorf("require receipt fields at %q: %w", "received", err)
	}
	var activate []uuid.UUID
	if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ?", wf.ID, "activate").
		Pluck("id", &activate).Error; err != nil {
		return fmt.Errorf("read transition %q: %w", "activate", err)
	}
	if len(activate) > 0 {
		if err := tx.Where("transition_id IN ? AND field_name IN ?", activate, keys).
			Delete(&models.TransitionFieldChange{}).Error; err != nil {
			return fmt.Errorf("move receipt fields off %q: %w", "activate", err)
		}
	}
	return platformDDDeclareFieldChanges(tx, platformAssignmentTypeKey, "confirm_receipt", keys...)
}

const (
	platformDDDirectiveCompletion = `{"key":"completion_rollup","config":{"work_type_key":"` + platformAssignmentTypeKey + `","task_type_key":"` + platformTaskTypeKey + `",` +
		`"plan_type_key":"` + platformExecutionPlanTypeKey + `","actual_key":"completion_rate","weight_key":"time_standard_days","plan_key":"parent_plan",` +
		`"rollup_key":"completion_rate","plan_progress_key":"progress_percent","completion_date_key":"actual_completion_date",` +
		`"plan_required_key":"plan_required","plan_required_values":["plan"]}}`
	platformDDDirectivePrimary = `{"key":"primary_assignment","config":{"assignment_type_key":"` + platformAssignmentTypeKey + `","link_type_key":"` + platformAssignmentLinkKey + `",` +
		`"body_key":"owning_body_id","assigned_body_key":"assigned_body","role_key":"role","primary_value":"primary","start_key":"start_date"}}`
	platformDDTaskPlanDefaults = `[{"key":"task_plan","config":{"task_type_key":"` + platformTaskTypeKey + `","assignment_type_key":"` + platformAssignmentTypeKey + `",` +
		`"decision_type_key":"` + platformDirectiveTypeKey + `","plan_type_key":"` + platformExecutionPlanTypeKey + `","plan_key":"parent_plan",` +
		`"plan_required_key":"plan_required","plan_required_values":["plan"],"rejected_states":["rejected"],` +
		`"sequence_key":"sequence","zero_keys":["planned_percent","completion_rate"]}}]`
	platformDDObstacleStamp = `[{"key":"stamp_on_create","config":{"date_keys":["raised_on"]}}]`
)

func platformDDRegister(tx *gorm.DB) error {
	dirCaps := platformDDAppendCapability(platformDDAppendCapability(platformDDDirective.capabilities, platformDDDirectiveRollup), platformDDDirectiveManager)
	dirCaps = platformDDAppendCapability(platformDDAppendCapability(dirCaps, platformDDDirectiveCompletion), platformDDDirectivePrimary)
	if err := platformDDSetCapabilities(tx, platformDirectiveTypeKey, dirCaps); err != nil {
		return err
	}
	if err := platformDDSetCapabilities(tx, platformTaskTypeKey, platformDDTaskPlanDefaults); err != nil {
		return err
	}
	if err := platformDDSetCapabilities(tx, platformObstacleTypeKey, platformDDObstacleStamp); err != nil {
		return err
	}

	for _, key := range []string{platformDirectiveTypeKey, platformAssignmentTypeKey} {
		t, err := platformDDTypeByKey(tx, key)
		if err != nil {
			return err
		}
		if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", t.ID, "completion_rate").
			Updates(map[string]any{"provenance": models.PlatformProvenanceAuto, "formula": "", "recompute_on": datatypes.JSON(`[]`),
				"help_text": "Weighted by each task's time standard where set; never typed.", "help_text_ar": "مرجّحة بالمعيار الزمني لكل مهمة إن وُجد؛ لا تُدخل يدوياً."}).Error; err != nil {
			return fmt.Errorf("roll %s.completion_rate up by weight: %w", key, err)
		}
	}

	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	plan, err := platformDDTypeByKey(tx, platformExecutionPlanTypeKey)
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, plan.ID, []platformDDField{{key: "progress_percent", label: "Progress Level / Percentage", labelAr: "مستوى التقدم / النسبة",
		kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
		help: "Rolled up from the plan's tasks; never typed.", helpAr: "محسوبة من مهام الخطة؛ لا تُدخل يدوياً."}}, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", plan.ID, "progress_percent").
		Update("sort_order", 140).Error; err != nil {
		return fmt.Errorf("order field %q: %w", "progress_percent", err)
	}

	obs, err := platformDDTypeByKey(tx, platformObstacleTypeKey)
	if err != nil {
		return err
	}
	closed, err := platformDDStateIDs(tx, platformObstacleTypeKey, "closed")
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, obs.ID, []platformDDField{
		{key: "raised_on", label: "Raised on", labelAr: "تاريخ الرفع",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
			help: "Written when the obstacle is recorded.", helpAr: "يُسجل عند تسجيل المعوق."},
		{key: "resolved_on", label: "Resolved on", labelAr: "تاريخ الحل",
			kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
			help: "Written when the obstacle closes.", helpAr: "يُسجل عند إغلاق المعوق."},
	}, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformObstacleTypeKey, err)
	}
	for i, key := range []string{"raised_on", "resolved_on"} {
		updates := map[string]any{"sort_order": 300 + i}
		if key == "resolved_on" {
			updates["required_mode"] = models.PlatformRequiredAtState
			updates["required_at_state_ids"] = closed
		}
		if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", obs.ID, key).Updates(updates).Error; err != nil {
			return fmt.Errorf("configure field %q: %w", key, err)
		}
	}
	if err := platformDDDeclareFieldChanges(tx, platformObstacleTypeKey, "close", "resolved_on"); err != nil {
		return err
	}
	if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", obs.ID).Updates(map[string]any{
		"reference_mode": models.PlatformReferenceModeParent, "reference_prefix": "", "reference_pattern": "EO-DIR-YYYY-NNN-O#",
	}).Error; err != nil {
		return fmt.Errorf("number obstacles from their decision: %w", err)
	}
	return nil
}

var platformDDClosureFieldKeys = []string{"implementation_outcome", "actual_completion_date", "final_deliverables"}

func platformDDClosureFields(tx *gorm.DB) error {
	dir, err := platformDDTypeByKey(tx, platformDirectiveTypeKey)
	if err != nil {
		return err
	}
	closed, err := platformDDStateIDs(tx, platformDirectiveTypeKey, "closed")
	if err != nil {
		return err
	}
	res := tx.Model(&models.PlatformFieldDef{}).
		Where("record_type_id = ? AND key IN ? AND deleted_at IS NULL", dir.ID, platformDDClosureFieldKeys).
		Updates(map[string]any{"required_mode": models.PlatformRequiredAtState, "required_at_state_ids": closed})
	if res.Error != nil {
		return fmt.Errorf("ask the closure outcome at closed: %w", res.Error)
	}
	if res.RowsAffected != int64(len(platformDDClosureFieldKeys)) {
		return fmt.Errorf("record type %q has %d of the closure fields %v", platformDirectiveTypeKey, res.RowsAffected, platformDDClosureFieldKeys)
	}
	return platformDDDeclareFieldChanges(tx, platformDirectiveTypeKey, "close", platformDDClosureFieldKeys...)
}

const platformDDCompletionEvidenceKey = "completion_evidence"

func platformDDClosureEvidence(tx *gorm.DB) error {
	dir, err := platformDDTypeByKey(tx, platformDirectiveTypeKey)
	if err != nil {
		return err
	}
	closed, err := platformDDStateIDs(tx, platformDirectiveTypeKey, "closed")
	if err != nil {
		return err
	}
	res := tx.Model(&models.PlatformFieldDef{}).
		Where("record_type_id = ? AND key = ? AND deleted_at IS NULL", dir.ID, platformDDCompletionEvidenceKey).
		Updates(map[string]any{"required_mode": models.PlatformRequiredAtState, "required_at_state_ids": closed})
	if res.Error != nil {
		return fmt.Errorf("require %q at closed: %w", platformDDCompletionEvidenceKey, res.Error)
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("record type %q has %d %q fields", platformDirectiveTypeKey, res.RowsAffected, platformDDCompletionEvidenceKey)
	}
	return platformDDDeclareFieldChanges(tx, platformDirectiveTypeKey, "close", platformDDCompletionEvidenceKey)
}

const (
	platformDDAssignmentManagerDefault = `{"pairs":[{"body_key":"assigned_body","manager_key":"supporting_user","default_only":true}]}`
	platformDDAssignmentBodiesDue      = `{"assignment_type_key":"` + platformAssignmentTypeKey + `","decision_type_key":"` + platformDirectiveTypeKey + `",` +
		`"body_key":"assigned_body","role_key":"role","primary_value":"primary","owner_key":"owning_body_id","due_key":"due_date"}`
	platformDDDirectivePrimaryGate = `{"assignment_type_key":"` + platformAssignmentTypeKey + `","link_type_key":"` + platformAssignmentLinkKey + `",` +
		`"body_key":"owning_body_id","assigned_body_key":"assigned_body","role_key":"role","primary_value":"primary","start_key":"start_date",` +
		`"required_for":["activate","send_for_plan"]}`
)

func platformDDAssignmentBodies(tx *gorm.DB) error {
	if err := platformDDReplaceCapabilityConfig(tx, platformAssignmentTypeKey, "body_manager", platformDDAssignmentManagerDefault); err != nil {
		return err
	}
	if err := platformDDReplaceCapabilityConfig(tx, platformAssignmentTypeKey, "assignment_bodies", platformDDAssignmentBodiesDue); err != nil {
		return err
	}
	if err := platformDDReplaceCapabilityConfig(tx, platformDirectiveTypeKey, "primary_assignment", platformDDDirectivePrimaryGate); err != nil {
		return err
	}
	asg, err := platformDDTypeByKey(tx, platformAssignmentTypeKey)
	if err != nil {
		return err
	}
	res := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ? AND deleted_at IS NULL", asg.ID, "supporting_user").
		Updates(map[string]any{"provenance": models.PlatformProvenanceUser,
			"help_text":    "Defaults to the head of the assigned department. The Executive Office can change it.",
			"help_text_ar": "يساوي رئيس الجهة المكلفة افتراضياً، ويمكن للمكتب التنفيذي تغييره."})
	if res.Error != nil {
		return fmt.Errorf("make %q editable: %w", "supporting_user", res.Error)
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("record type %q has %d %q fields", platformAssignmentTypeKey, res.RowsAffected, "supporting_user")
	}
	return nil
}

const platformDDPlanRouteByKind = `{"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
	`"approved_states":["approved"],"plan_required_key":"plan_required","plan_required_values":["plan"],` +
	`"plan_transitions":["send_for_plan"],"direct_transitions":["activate"],` +
	`"approve_transitions":["approve_plan","start_execution"],"kind_key":"record_kind","plan_kinds":["decision"]}`

func platformDDPlanForDecisions(tx *gorm.DB) error {
	if err := platformDDReplaceCapabilityConfig(tx, platformDirectiveTypeKey, "plan_route", platformDDPlanRouteByKind); err != nil {
		return err
	}
	dir, err := platformDDTypeByKey(tx, platformDirectiveTypeKey)
	if err != nil {
		return err
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ? AND deleted_at IS NULL", dir.ID, "plan_required").
		Updates(map[string]any{"help_text": "Decisions only. Decides whether the planning stages apply.",
			"help_text_ar": "للقرارات فقط. يحدد ما إذا كانت مراحل التخطيط تنطبق."}).Error; err != nil {
		return fmt.Errorf("describe %q: %w", "plan_required", err)
	}
	return nil
}

func platformDDPreviousLink(tx *gorm.DB) error {
	dir, err := platformDDTypeByKey(tx, platformDirectiveTypeKey)
	if err != nil {
		return err
	}
	var n int64
	if err := tx.Model(&models.PlatformLinkType{}).Where("key = ?", platformPreviousLinkKey).Count(&n).Error; err != nil {
		return fmt.Errorf("check link type %q: %w", platformPreviousLinkKey, err)
	}
	if n == 0 {
		lt, err := platformLinkTypeRow(platformLinkTypeSpec{
			key: platformPreviousLinkKey, label: "Previous decision or directive",
			childTypeKey: platformDirectiveTypeKey, parentTypeKeys: []string{platformDirectiveTypeKey},
			cardinality: models.PlatformCardinalityOne,
		}, map[string]uuid.UUID{platformDirectiveTypeKey: dir.ID})
		if err != nil {
			return err
		}
		lt.LabelAr = "القرار أو التوجيه السابق"
		if err := tx.Create(&lt).Error; err != nil {
			return fmt.Errorf("create link type %q: %w", platformPreviousLinkKey, err)
		}
	}
	config := `{"target_type_key":"` + platformDirectiveTypeKey + `","link_type_key":"` + platformPreviousLinkKey + `"}`
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ? AND deleted_at IS NULL", dir.ID, "previous_record").
		Updates(map[string]any{"config": datatypes.JSON(config),
			"help_text":    "Optional. The earlier decision or directive this one follows. Fixed once saved.",
			"help_text_ar": "اختياري. القرار أو التوجيه السابق الذي يتبعه هذا السجل. لا يمكن تغييره بعد الحفظ."}).Error; err != nil {
		return fmt.Errorf("link %q: %w", "previous_record", err)
	}
	return nil
}

func platformDDAssignmentAssignee(tx *gorm.DB) error {
	asg, err := platformDDTypeByKey(tx, platformAssignmentTypeKey)
	if err != nil {
		return err
	}
	pattern := "^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"
	if err := tx.Exec(`UPDATE platform_records SET assigned_user_id = CASE
			WHEN "values"->>'assignment_owner' ~ ? THEN ("values"->>'assignment_owner')::uuid
			ELSE ("values"->>'supporting_user')::uuid END
		WHERE record_type_id = ? AND assigned_user_id IS NULL
			AND ("values"->>'assignment_owner' ~ ? OR "values"->>'supporting_user' ~ ?)`,
		pattern, asg.ID, pattern, pattern).Error; err != nil {
		return fmt.Errorf("fill the assigned user of %q records: %w", platformAssignmentTypeKey, err)
	}
	return nil
}

func platformDDAdminView(tx *gorm.DB) error {
	var role models.Role
	if err := tx.Where("code = ?", platformAdminRoleCode).Limit(1).Find(&role).Error; err != nil {
		return fmt.Errorf("read role %q: %w", platformAdminRoleCode, err)
	}
	if role.ID == uuid.Nil {
		log.Printf("EO DIR/DRF seed: role %q not found; its view grants were skipped", platformAdminRoleCode)
		return nil
	}
	var perms []models.Permission
	if err := tx.Where("code LIKE ? OR code IN ?", "platform:%:view",
		[]string{"platform:records:view_all_bodies", "platform:records:view_all_classifications"}).Find(&perms).Error; err != nil {
		return fmt.Errorf("read view permissions for %q: %w", platformAdminRoleCode, err)
	}
	if len(perms) == 0 {
		return nil
	}
	if err := tx.Model(&role).Association("Permissions").Append(perms); err != nil {
		return fmt.Errorf("grant view permissions to %q: %w", platformAdminRoleCode, err)
	}
	return nil
}

func platformDDReceiptForm(tx *gorm.DB) error {
	if err := platformDDDeclareFieldChanges(tx, platformAssignmentTypeKey, "confirm_receipt", "receipt_notes"); err != nil {
		return err
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(platformAssignmentTypeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", platformAssignmentTypeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", platformAssignmentTypeKey)
	}
	var ids []uuid.UUID
	if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ?", wf.ID, "confirm_receipt").
		Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("read transition %q: %w", "confirm_receipt", err)
	}
	if len(ids) == 0 {
		return fmt.Errorf("workflow of %q has no transition %q", platformAssignmentTypeKey, "confirm_receipt")
	}
	order := map[string]int{"assignment_owner": 1, "receipt_notes": 2, "receipt_date": 3}
	for key, pos := range order {
		if err := tx.Model(&models.TransitionFieldChange{}).Where("transition_id IN ? AND field_name = ?", ids, key).
			Updates(map[string]any{"is_required": key == "assignment_owner", "sort_order": pos}).Error; err != nil {
			return fmt.Errorf("set field change %q on %q: %w", key, "confirm_receipt", err)
		}
	}
	asg, err := platformDDTypeByKey(tx, platformAssignmentTypeKey)
	if err != nil {
		return err
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", asg.ID, "receipt_date").
		Updates(map[string]any{"help_text": "Set to today when receipt is confirmed.", "help_text_ar": "يُسجل تاريخ اليوم عند تأكيد الاستلام."}).Error; err != nil {
		return fmt.Errorf("describe %q: %w", "receipt_date", err)
	}
	return nil
}

var platformDDCorrectiveActionField = platformDDField{key: "corrective_action", label: "Corrective Action", labelAr: "الإجراء التصحيحي",
	kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
	help:   "Asked once the item is past its due date: what will be done to finish it.",
	helpAr: "يطلب بعد تجاوز تاريخ الاستحقاق: ما الذي سيتم لإنجاز العمل."}

var platformDDReasonedChanges = []struct {
	typeKey, config string
}{
	{platformDirectiveTypeKey, `{"reason_key":"change_reason","date_keys":["due_date"],"owner_keys":["assigned_user_id","owning_body_id"],"scope_keys":["description"]}`},
	{platformAssignmentTypeKey, `{"reason_key":"change_reason","date_keys":["start_date","due_date"],"owner_keys":["assignment_owner","assigned_body"],"scope_keys":["scope"]}`},
	{platformTaskTypeKey, `{"reason_key":"change_reason","date_keys":["due_date"],"owner_keys":["owner","responsible_party"],"scope_keys":["task_text"]}`},
	{platformExecutionPlanTypeKey, `{"reason_key":"change_reason","date_keys":["plan_start","plan_submission_date"],"owner_keys":["plan_owner"],"scope_keys":["plan_summary","key_deliverables","targets"]}`},
}

var platformDDLateReasons = []struct {
	typeKey, config string
	transitions     []string
}{
	{platformDirectiveTypeKey, `{"reason_key":"delay_reason","action_key":"corrective_action","transitions":["request_closure","rework"]}`,
		[]string{"request_closure", "rework"}},
	{platformAssignmentTypeKey, `{"reason_key":"delay_reason","action_key":"corrective_action","transitions":["confirm_receipt","activate","complete"]}`,
		[]string{"confirm_receipt", "activate", "complete"}},
}

func platformDDReasons(tx *gorm.DB) error {
	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	for i, l := range platformDDLateReasons {
		t, err := platformDDTypeByKey(tx, l.typeKey)
		if err != nil {
			return err
		}
		if err := platformDDApplyFields(tx, t.ID, []platformDDField{platformDDCorrectiveActionField}, nil, baseFields); err != nil {
			return fmt.Errorf("record type %q: %w", l.typeKey, err)
		}
		if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", t.ID, "corrective_action").
			Update("sort_order", 290+i).Error; err != nil {
			return fmt.Errorf("place corrective_action on %q: %w", l.typeKey, err)
		}
		if _, _, err := platformAddCapability(tx, l.typeKey, "late_reason", l.config); err != nil {
			return err
		}
		for _, code := range l.transitions {
			if err := platformDDDeclareFieldChanges(tx, l.typeKey, code, "delay_reason", "corrective_action"); err != nil {
				return err
			}
		}
	}
	for _, r := range platformDDReasonedChanges {
		if _, _, err := platformAddCapability(tx, r.typeKey, "reasoned_changes", r.config); err != nil {
			return err
		}
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(platformTaskTypeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", platformTaskTypeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", platformTaskTypeKey)
	}
	var starts []models.WorkflowTransition
	if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, "start").Find(&starts).Error; err != nil {
		return fmt.Errorf("read the start transition of %q: %w", platformTaskTypeKey, err)
	}
	if len(starts) == 0 {
		return fmt.Errorf("workflow of %q has no start transition", platformTaskTypeKey)
	}
	for i := range starts {
		if err := tx.Model(&starts[i]).Association("AllowedRoles").Clear(); err != nil {
			return fmt.Errorf("open the start of %q to its owner: %w", platformTaskTypeKey, err)
		}
	}
	return nil
}

const platformNonCoopTransition = "report_non_cooperation"

var platformDDNonCoopFields = []platformDDField{
	{key: "noncoop_request", label: "Unanswered support request", labelAr: "طلب الدعم الذي لم يُستجب له",
		kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		config: `{"target_type_key":"` + platformSupportRequestTypeKey + `"}`,
		help:   "The written support request the assistant did not answer. Chosen when reporting non-cooperation.",
		helpAr: "طلب الدعم المكتوب الذي لم يستجب له المساعد. يُختار عند الإبلاغ عن عدم التعاون."},
	{key: "noncoop_contact", label: "Recorded contact", labelAr: "التواصل المسجل",
		kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
		help:   "The last contact with the assistant recorded in this task for that request. Filled in by the system.",
		helpAr: "آخر تواصل مع المساعد مسجل في هذه المهمة لذلك الطلب. يملؤه النظام."},
}

const platformNonCoopConfig = `{"transitions":["` + platformNonCoopTransition + `"],"request_key":"noncoop_request","contact_key":"noncoop_contact",` +
	`"request_type_key":"` + platformSupportRequestTypeKey + `","approved_states":["sent","closed"],"owner_key":"owner"}`

func platformDDNonCooperation(tx *gorm.DB) error {
	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	task, err := platformDDTypeByKey(tx, platformTaskTypeKey)
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, task.ID, platformDDNonCoopFields, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformTaskTypeKey, err)
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(platformTaskTypeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", platformTaskTypeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", platformTaskTypeKey)
	}
	spec := platformTransitionSpec{code: platformNonCoopTransition, name: "Report non-cooperation", requireComment: true,
		why: "AC-19: the task owner reports, inside the task, an assistant who did not give the support asked for in writing, with the documents that show it."}
	for i, code := range []string{"open", "in_progress"} {
		var st models.WorkflowState
		if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, code).Limit(1).Find(&st).Error; err != nil {
			return fmt.Errorf("read state %q of %q: %w", code, platformTaskTypeKey, err)
		}
		if st.ID == uuid.Nil {
			return fmt.Errorf("workflow of %q has no state %q", platformTaskTypeKey, code)
		}
		if err := platformSeedPilotTransition(tx, wf.ID, spec, st.ID, st.ID, 20+i, nil); err != nil {
			return err
		}
	}
	var transitions []models.WorkflowTransition
	if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, platformNonCoopTransition).Find(&transitions).Error; err != nil {
		return fmt.Errorf("read transition %q: %w", platformNonCoopTransition, err)
	}
	mandatory, multiple := true, true
	for _, tr := range transitions {
		if err := tx.Model(&models.WorkflowTransition{}).Where("id = ?", tr.ID).
			Update("name_ar", "الإبلاغ عن عدم التعاون").Error; err != nil {
			return fmt.Errorf("name transition %q: %w", platformNonCoopTransition, err)
		}
		var n int64
		if err := tx.Model(&models.TransitionRequirement{}).
			Where("transition_id = ? AND requirement_type = ?", tr.ID, "attachment").Count(&n).Error; err != nil {
			return fmt.Errorf("check the attachment requirement of %q: %w", platformNonCoopTransition, err)
		}
		if n == 0 {
			if err := tx.Create(&models.TransitionRequirement{
				ID: uuid.New(), TransitionID: tr.ID, RequirementType: "attachment",
				IsMandatory: &mandatory, IsMultiple: &multiple,
				ErrorMessage: "Attach the documents that show the support was asked for and not given.",
			}).Error; err != nil {
				return fmt.Errorf("create the attachment requirement of %q: %w", platformNonCoopTransition, err)
			}
		}
	}
	if err := platformDDDeclareFieldChanges(tx, platformTaskTypeKey, platformNonCoopTransition, "noncoop_request"); err != nil {
		return err
	}
	if err := tx.Model(&models.TransitionFieldChange{}).
		Where("field_name = ? AND transition_id IN (SELECT id FROM workflow_transitions WHERE workflow_id = ? AND code = ?)", "noncoop_request", wf.ID, platformNonCoopTransition).
		Update("is_required", true).Error; err != nil {
		return fmt.Errorf("require %q on %q: %w", "noncoop_request", platformNonCoopTransition, err)
	}
	if _, _, err := platformAddCapability(tx, platformTaskTypeKey, "non_cooperation", platformNonCoopConfig); err != nil {
		return err
	}
	return nil
}

const platformNonCoopOutcomeOptions = `{"options":[` +
	`{"value":"resolved","label":"Resolved","label_ar":"تم الحل"},` +
	`{"value":"not_resolved","label":"Not resolved","label_ar":"لم يتم الحل"}]}`

const platformNonCoopStatusOptions = `{"options":[` +
	`{"value":"reported","label":"Reported","label_ar":"تم الإبلاغ"},` +
	`{"value":"summoned","label":"Parties summoned","label_ar":"تم استدعاء الطرفين"},` +
	`{"value":"resolved","label":"Resolved","label_ar":"تم الحل"},` +
	`{"value":"not_resolved","label":"Not resolved","label_ar":"لم يتم الحل"},` +
	`{"value":"escalated","label":"Escalated","label_ar":"تم التصعيد"}]}`

var platformDDMeetingFields = []platformDDField{
	{key: "noncoop_status", label: "Non-cooperation status", labelAr: "حالة بلاغ عدم التعاون",
		kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever, config: platformNonCoopStatusOptions,
		help: "Where the non-cooperation report stands. Filled in by the system.", helpAr: "مرحلة بلاغ عدم التعاون. يملؤه النظام."},
	{key: "meeting_date", label: "Meeting date", labelAr: "تاريخ الاجتماع",
		kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "The date of the Executive Office's meeting with both parties.", helpAr: "تاريخ اجتماع المكتب التنفيذي مع الطرفين."},
	{key: "meeting_summoned", label: "Summoned", labelAr: "المستدعون",
		kind: models.PlatformKindMultiUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "The people summoned to the meeting: at least the task owner and the assistant.", helpAr: "الأشخاص المستدعون إلى الاجتماع: مالك المهمة والمساعد على الأقل."},
	{key: "meeting_attended", label: "Attended", labelAr: "الحاضرون",
		kind: models.PlatformKindMultiUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "The summoned people who attended the meeting.", helpAr: "المستدعون الذين حضروا الاجتماع."},
	{key: "meeting_outcome", label: "Meeting outcome", labelAr: "نتيجة الاجتماع",
		kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever, config: platformNonCoopOutcomeOptions,
		help: "Whether the meeting resolved the dispute.", helpAr: "هل حسم الاجتماع الخلاف."},
}

const platformNonCoopMeetingConfig = `{"status_key":"noncoop_status","request_key":"noncoop_request","assistant_key":"assistant","owner_key":"owner",` +
	`"date_key":"meeting_date","summoned_key":"meeting_summoned","attended_key":"meeting_attended","outcome_key":"meeting_outcome",` +
	`"report_transitions":["` + platformNonCoopTransition + `"],"summon_transitions":["summon_parties"],` +
	`"outcome_transitions":["record_meeting_outcome"],"escalate_transitions":["escalate_non_cooperation"]}`

var platformDDMeetingSteps = []struct {
	spec     platformTransitionSpec
	nameAr   string
	required []string
	optional []string
}{
	{platformTransitionSpec{code: "summon_parties", name: "Summon both parties",
		why: "AC-20.1: on a non-cooperation report the Executive Office summons the task owner and the assistant to a meeting held outside the platform."},
		"استدعاء الطرفين", []string{"meeting_date", "meeting_summoned"}, nil},
	{platformTransitionSpec{code: "record_meeting_outcome", name: "Record meeting outcome", requireComment: true,
		why: "AC-20.2, AC-20.4: the Executive Office records who attended and whether the dispute was resolved."},
		"تسجيل نتيجة الاجتماع", []string{"meeting_attended", "meeting_outcome"}, []string{"meeting_date"}},
	{platformTransitionSpec{code: "escalate_non_cooperation", name: "Escalate non-cooperation", requireComment: true,
		why: "AC-20.3: when the meeting did not resolve the dispute, the escalation step opens."},
		"تصعيد عدم التعاون", nil, nil},
}

func platformDDNonCoopMeeting(tx *gorm.DB) error {
	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	task, err := platformDDTypeByKey(tx, platformTaskTypeKey)
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, task.ID, platformDDMeetingFields, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformTaskTypeKey, err)
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(platformTaskTypeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", platformTaskTypeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", platformTaskTypeKey)
	}
	roles, err := platformPilotTransitionRoles(tx)
	if err != nil {
		return err
	}
	for n, step := range platformDDMeetingSteps {
		for i, code := range []string{"open", "in_progress"} {
			var st models.WorkflowState
			if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, code).Limit(1).Find(&st).Error; err != nil {
				return fmt.Errorf("read state %q of %q: %w", code, platformTaskTypeKey, err)
			}
			if st.ID == uuid.Nil {
				return fmt.Errorf("workflow of %q has no state %q", platformTaskTypeKey, code)
			}
			if err := platformSeedPilotTransition(tx, wf.ID, step.spec, st.ID, st.ID, 30+2*n+i, roles); err != nil {
				return err
			}
		}
		if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ?", wf.ID, step.spec.code).
			Update("name_ar", step.nameAr).Error; err != nil {
			return fmt.Errorf("name transition %q: %w", step.spec.code, err)
		}
		keys := append(append([]string{}, step.required...), step.optional...)
		if len(keys) > 0 {
			if err := platformDDDeclareFieldChanges(tx, platformTaskTypeKey, step.spec.code, keys...); err != nil {
				return err
			}
		}
		if len(step.required) > 0 {
			if err := tx.Model(&models.TransitionFieldChange{}).
				Where("field_name IN ? AND transition_id IN (SELECT id FROM workflow_transitions WHERE workflow_id = ? AND code = ?)", step.required, wf.ID, step.spec.code).
				Update("is_required", true).Error; err != nil {
				return fmt.Errorf("require the fields of %q: %w", step.spec.code, err)
			}
		}
	}
	var summons []models.WorkflowTransition
	if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, "summon_parties").Find(&summons).Error; err != nil {
		return fmt.Errorf("read transition %q: %w", "summon_parties", err)
	}
	cfg, _ := json.Marshal(map[string]any{
		"recipients": []string{"field:meeting_summoned"},
		"title":      "Executive Office meeting on {{reference}}",
		"message":    "The Executive Office summons you to a meeting on {{meeting_date}} about the non-cooperation report on task {{reference}}.",
	})
	for _, tr := range summons {
		var n int64
		if err := tx.Model(&models.TransitionAction{}).Where("transition_id = ? AND action_type = ?", tr.ID, "notification").Count(&n).Error; err != nil {
			return fmt.Errorf("check the summons notice on %q: %w", tr.Code, err)
		}
		if n > 0 {
			continue
		}
		if err := tx.Create(&models.TransitionAction{
			ID: uuid.New(), TransitionID: tr.ID, ActionType: "notification",
			Name: "Summons notice", Description: "Tells everyone summoned the meeting date.",
			Config: string(cfg), IsActive: true, ExecutionOrder: 10,
		}).Error; err != nil {
			return fmt.Errorf("create the summons notice on %q: %w", tr.Code, err)
		}
	}
	if _, _, err := platformAddCapability(tx, platformTaskTypeKey, "noncoop_meeting", platformNonCoopMeetingConfig); err != nil {
		return err
	}
	return nil
}

const platformNonCoopStatusOptionsHE = `{"options":[` +
	`{"value":"reported","label":"Reported","label_ar":"تم الإبلاغ"},` +
	`{"value":"summoned","label":"Parties summoned","label_ar":"تم استدعاء الطرفين"},` +
	`{"value":"resolved","label":"Resolved","label_ar":"تم الحل"},` +
	`{"value":"not_resolved","label":"Not resolved","label_ar":"لم يتم الحل"},` +
	`{"value":"escalated","label":"Raised to H.E.","label_ar":"مرفوع إلى سعادة الأمين العام"},` +
	`{"value":"he_directed","label":"H.E. direction recorded","label_ar":"تم تسجيل توجيه سعادة الأمين العام"}]}`

var platformDDRaiseHEFields = []platformDDField{
	{key: "he_statement", label: "Statement to H.E.", labelAr: "البيان المرفوع إلى سعادة الأمين العام",
		kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "States that the task owner is not receiving the support needed.", helpAr: "يبين أن مالك المهمة لا يتلقى الدعم اللازم."},
	{key: "platform_opinion", label: "Executive Office opinion", labelAr: "رأي المكتب التنفيذي",
		kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "The Executive Office's opinion on the dispute.", helpAr: "رأي المكتب التنفيذي في الخلاف."},
	{key: "he_direction", label: "H.E. direction", labelAr: "توجيه سعادة الأمين العام",
		kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "H.E.'s direction, recorded by the Executive Office on his behalf.", helpAr: "توجيه سعادة الأمين العام، يسجله المكتب التنفيذي نيابة عنه."},
	{key: "he_direction_date", label: "Direction date", labelAr: "تاريخ التوجيه",
		kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
		help: "The date H.E. gave the direction.", helpAr: "تاريخ صدور توجيه سعادة الأمين العام."},
	{key: "he_direction_recorded_by", label: "Direction recorded by", labelAr: "سجّل التوجيه",
		kind: models.PlatformKindUser, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
		help: "The Executive Office member who recorded the direction. Filled in by the system.", helpAr: "عضو المكتب التنفيذي الذي سجّل التوجيه. يملؤه النظام."},
	{key: "he_direction_recorded_at", label: "Direction recorded at", labelAr: "وقت تسجيل التوجيه",
		kind: models.PlatformKindDateTime, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
		help: "When the direction was recorded. Filled in by the system.", helpAr: "وقت تسجيل التوجيه. يملؤه النظام."},
}

const platformNonCoopMeetingConfigHE = `{"status_key":"noncoop_status","request_key":"noncoop_request","assistant_key":"assistant","owner_key":"owner",` +
	`"date_key":"meeting_date","summoned_key":"meeting_summoned","attended_key":"meeting_attended","outcome_key":"meeting_outcome",` +
	`"report_transitions":["` + platformNonCoopTransition + `"],"summon_transitions":["summon_parties"],` +
	`"outcome_transitions":["record_meeting_outcome"],"escalate_transitions":["escalate_non_cooperation"],` +
	`"statement_key":"he_statement","opinion_key":"platform_opinion","direction_key":"he_direction","direction_date_key":"he_direction_date",` +
	`"recorder_key":"he_direction_recorded_by","recorded_at_key":"he_direction_recorded_at","direction_transitions":["record_he_direction"]}`

func platformDDReplaceCapabilityConfig(tx *gorm.DB, typeKey, capKey, config string) error {
	ty, err := platformDDTypeByKey(tx, typeKey)
	if err != nil {
		return err
	}
	var caps []map[string]json.RawMessage
	if len(ty.Capabilities) > 0 {
		if err := json.Unmarshal(ty.Capabilities, &caps); err != nil {
			return fmt.Errorf("%s capabilities do not decode: %w", typeKey, err)
		}
	}
	found := false
	for _, c := range caps {
		var key string
		if err := json.Unmarshal(c["key"], &key); err == nil && key == capKey {
			c["config"] = json.RawMessage(config)
			found = true
		}
	}
	if !found {
		return fmt.Errorf("%s has no %s capability to update", typeKey, capKey)
	}
	blob, err := json.Marshal(caps)
	if err != nil {
		return fmt.Errorf("encode %s capabilities: %w", typeKey, err)
	}
	return tx.Model(&models.PlatformRecordType{}).Where("id = ?", ty.ID).Update("capabilities", datatypes.JSON(blob)).Error
}

func platformDDNonCoopRaiseHE(tx *gorm.DB) error {
	_, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return err
	}
	task, err := platformDDTypeByKey(tx, platformTaskTypeKey)
	if err != nil {
		return err
	}
	if err := platformDDApplyFields(tx, task.ID, platformDDRaiseHEFields, nil, baseFields); err != nil {
		return fmt.Errorf("record type %q: %w", platformTaskTypeKey, err)
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ? AND key = ?", task.ID, "noncoop_status").
		Update("config", datatypes.JSON(platformNonCoopStatusOptionsHE)).Error; err != nil {
		return fmt.Errorf("update the options of %q: %w", "noncoop_status", err)
	}
	var wf models.Workflow
	if err := tx.Where("code = ?", platformWorkflowCode(platformTaskTypeKey)).Limit(1).Find(&wf).Error; err != nil {
		return fmt.Errorf("read workflow of %q: %w", platformTaskTypeKey, err)
	}
	if wf.ID == uuid.Nil {
		return fmt.Errorf("record type %q has no workflow", platformTaskTypeKey)
	}
	if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ?", wf.ID, "escalate_non_cooperation").
		Updates(map[string]any{"name": "Raise to H.E.", "name_ar": "الرفع إلى سعادة الأمين العام",
			"description":    "AC-21.1: the Executive Office raises an unresolved dispute to H.E. with a statement and its opinion. The task owner cannot.",
			"description_ar": "AC-21.1: the Executive Office raises an unresolved dispute to H.E. with a statement and its opinion. The task owner cannot."}).Error; err != nil {
		return fmt.Errorf("rename %q: %w", "escalate_non_cooperation", err)
	}
	roles, err := platformPilotTransitionRoles(tx)
	if err != nil {
		return err
	}
	spec := platformTransitionSpec{code: "record_he_direction", name: "Record H.E. direction",
		why: "AC-21.2: the Executive Office records H.E.'s direction on his behalf, with its date and who recorded it."}
	for i, code := range []string{"open", "in_progress"} {
		var st models.WorkflowState
		if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, code).Limit(1).Find(&st).Error; err != nil {
			return fmt.Errorf("read state %q of %q: %w", code, platformTaskTypeKey, err)
		}
		if st.ID == uuid.Nil {
			return fmt.Errorf("workflow of %q has no state %q", platformTaskTypeKey, code)
		}
		if err := platformSeedPilotTransition(tx, wf.ID, spec, st.ID, st.ID, 40+i, roles); err != nil {
			return err
		}
	}
	if err := tx.Model(&models.WorkflowTransition{}).Where("workflow_id = ? AND code = ?", wf.ID, spec.code).
		Update("name_ar", "تسجيل توجيه سعادة الأمين العام").Error; err != nil {
		return fmt.Errorf("name transition %q: %w", spec.code, err)
	}
	for _, step := range []struct {
		code string
		keys []string
	}{{"escalate_non_cooperation", []string{"he_statement", "platform_opinion"}}, {spec.code, []string{"he_direction", "he_direction_date"}}} {
		if err := platformDDDeclareFieldChanges(tx, platformTaskTypeKey, step.code, step.keys...); err != nil {
			return err
		}
		if err := tx.Model(&models.TransitionFieldChange{}).
			Where("field_name IN ? AND transition_id IN (SELECT id FROM workflow_transitions WHERE workflow_id = ? AND code = ?)", step.keys, wf.ID, step.code).
			Update("is_required", true).Error; err != nil {
			return fmt.Errorf("require the fields of %q: %w", step.code, err)
		}
	}
	return platformDDReplaceCapabilityConfig(tx, platformTaskTypeKey, "noncoop_meeting", platformNonCoopMeetingConfigHE)
}
