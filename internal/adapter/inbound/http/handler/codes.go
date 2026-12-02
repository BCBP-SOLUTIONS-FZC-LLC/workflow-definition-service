package handler

type ErrCode string

const (
	CodeNotFound             ErrCode = "NOT_FOUND"
	CodeUnauthorized         ErrCode = "UNAUTHORIZED"
	CodeForbidden            ErrCode = "FORBIDDEN"
	CodeBadRequest           ErrCode = "BAD_REQUEST"
	CodeDraftAlreadyExists   ErrCode = "DRAFT_ALREADY_EXISTS"
	CodeDraftNotFound        ErrCode = "DRAFT_NOT_FOUND"
	CodeNoActiveVersion      ErrCode = "NO_ACTIVE_VERSION"
	CodeDuplicateKey         ErrCode = "DUPLICATE_TEMPLATE_KEY"
	CodeDraftConcurrency     ErrCode = "DRAFT_CONCURRENCY"
	CodeInvalidStatus        ErrCode = "INVALID_VERSION_STATUS"
	CodeActiveInstances      ErrCode = "ACTIVE_INSTANCES_EXIST"
	CodeStructuralDiv        ErrCode = "STRUCTURAL_DIVERGENCE"
	CodeModuleProcessID      ErrCode = "MODULE_PROCESS_ID_CONFLICT"
	CodeModuleInUse          ErrCode = "MODULE_IN_USE"
	CodePlanQuota            ErrCode = "PLAN_QUOTA_EXCEEDED"
	CodeAssigneeIneligible   ErrCode = "ASSIGNEE_INELIGIBLE"
	CodeUpstream             ErrCode = "UPSTREAM_UNAVAILABLE"
	CodeIdempotencyReplay    ErrCode = "IDEMPOTENCY_KEY_REPLAY"
	CodeIdempotencyRunning   ErrCode = "IDEMPOTENCY_REQUEST_IN_PROGRESS"
	CodeBPMNValidation       ErrCode = "BPMN_VALIDATION_FAILED"
	CodeInvalidBPMNXML       ErrCode = "INVALID_BPMN_XML"
	CodePayloadTooLarge      ErrCode = "PAYLOAD_TOO_LARGE"
	CodeUnsupportedMediaType ErrCode = "UNSUPPORTED_MEDIA_TYPE"
	CodeInternal             ErrCode = "INTERNAL_ERROR"
	CodeInvalidInput         ErrCode = "INVALID_INPUT"
	CodeEventDecodeFailed    ErrCode = "EVENT_DECODE_FAILED"
)

var codeTitles = map[ErrCode]string{
	CodeNotFound:             "Resource Not Found",
	CodeUnauthorized:         "Unauthorized",
	CodeForbidden:            "Forbidden",
	CodeBadRequest:           "Bad Request",
	CodeDraftAlreadyExists:   "Draft Already Exists",
	CodeDraftNotFound:        "Draft Not Found",
	CodeNoActiveVersion:      "No Active Version",
	CodeDuplicateKey:         "Duplicate Template Key",
	CodeDraftConcurrency:     "Draft Concurrency Violation",
	CodeInvalidStatus:        "Invalid Version Status",
	CodeActiveInstances:      "Active Instances Exist",
	CodeStructuralDiv:        "Structural Divergence",
	CodeModuleProcessID:      "Module Process Id Conflict",
	CodeModuleInUse:          "Module In Use",
	CodePlanQuota:            "Plan Quota Exceeded",
	CodeAssigneeIneligible:   "Assignee Ineligible",
	CodeUpstream:             "Upstream Service Unavailable",
	CodeIdempotencyReplay:    "Idempotency Key Replay",
	CodeIdempotencyRunning:   "Idempotency Request In Progress",
	CodeBPMNValidation:       "BPMN Validation Failed",
	CodeInvalidBPMNXML:       "Invalid BPMN XML",
	CodePayloadTooLarge:      "Payload Too Large",
	CodeUnsupportedMediaType: "Unsupported Media Type",
	CodeInternal:             "Internal Server Error",
	CodeInvalidInput:         "Invalid Input",
	CodeEventDecodeFailed:    "Event Decode Failed",
}
