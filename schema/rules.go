package schema

// Rule ids are part of the report's JSON and are stable: a rule may be added, but an id
// is never reused for a different meaning.
const (
	// Refusals: the file set cannot be accepted as written.
	ruleSyntax           = "syntax"
	ruleFileName         = "file-name"
	ruleFileContent      = "file-content"
	ruleFileTooLarge     = "file-too-large"
	ruleTxmodeValue      = "txmode-value"
	ruleNonTransactional = "non-transactional-statement"
	ruleTxControl        = "transaction-control"
	ruleMetaCommand      = "psql-meta-command"
	ruleCopyStdin        = "copy-from-stdin"
	ruleStringsSetting   = "standard-conforming-strings"
	ruleSessionSetting   = "session-setting"
	ruleHeaderChar       = "header-character"
	ruleOrder            = "order"
	ruleChanged          = "changed"
	ruleLimits           = "limits"

	// Destructive changes: the file deletes or may rewrite data.
	ruleDropTable  = "drop-table"
	ruleDropSchema = "drop-schema"
	ruleDropColumn = "drop-column"
	ruleTruncate   = "truncate"
	ruleDeleteAll  = "delete-without-where"
	ruleColumnType = "column-type-change"
	// Added later; the ids above keep their meaning.
	ruleDropCascade   = "drop-cascade"
	ruleDropExtension = "drop-extension"
	ruleDropOwned     = "drop-owned"
	ruleDropMatView   = "drop-materialized-view"
	ruleDropSequence  = "drop-sequence"
	ruleDropDatabase  = "drop-database"
	ruleUpdateAll     = "update-without-where"
	ruleTypeAttribute = "type-attribute-change"
	ruleDoBlock       = "do-block"
	ruleMergeChange   = "merge-update-or-delete"

	// Hazards: the statement holds a lock that can block the application.
	ruleIndexLocks          = "create-index-locks"
	ruleDropIndexLocks      = "drop-index-locks"
	ruleReindexLocks        = "reindex-locks"
	ruleConstraintValidates = "constraint-validation-locks"
	ruleConstraintIndex     = "constraint-index-locks"
	ruleTypeRewrite         = "column-type-rewrite"
	ruleSetNotNull          = "set-not-null-scan"
	ruleTableRewrite        = "table-rewrite"
	ruleRefreshLocks        = "refresh-locks"
	ruleExplicitLock        = "explicit-lock"

	// Lint: warnings that do not block.
	ruleNotRerunnable  = "not-rerunnable"
	ruleDirectivePlace = "directive-not-in-header"
	ruleEmptyFile      = "empty-file"
	ruleRemovedFromSet = "removed"
	ruleEnumValueUsed  = "enum-value-used-in-transaction"
	ruleOpaqueBody     = "opaque-body"
	ruleTempTable      = "temp-table-in-txmode-none"
)

// allRules lists every rule id; a test checks that each one is exercised.
var allRules = []string{
	ruleSyntax, ruleFileName, ruleFileContent, ruleFileTooLarge, ruleTxmodeValue,
	ruleNonTransactional, ruleTxControl, ruleMetaCommand, ruleCopyStdin, ruleStringsSetting,
	ruleSessionSetting, ruleHeaderChar, ruleOrder, ruleChanged, ruleLimits,
	ruleDropTable, ruleDropSchema, ruleDropColumn, ruleTruncate, ruleDeleteAll, ruleColumnType,
	ruleDropCascade, ruleDropExtension, ruleDropOwned, ruleDropMatView, ruleDropSequence,
	ruleDropDatabase, ruleUpdateAll, ruleTypeAttribute, ruleDoBlock, ruleMergeChange,
	ruleIndexLocks, ruleDropIndexLocks, ruleReindexLocks, ruleConstraintValidates,
	ruleConstraintIndex, ruleTypeRewrite, ruleSetNotNull, ruleTableRewrite, ruleRefreshLocks,
	ruleExplicitLock,
	ruleNotRerunnable, ruleDirectivePlace, ruleEmptyFile, ruleRemovedFromSet, ruleEnumValueUsed,
	ruleOpaqueBody, ruleTempTable,
}
