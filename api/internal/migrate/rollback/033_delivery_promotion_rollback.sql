-- Rollback: 033_delivery_promotion_rollback
DROP INDEX IF EXISTS deployment_rollbacks_executed_by_idx;
DROP INDEX IF EXISTS deployment_rollbacks_observed_idx;
DROP INDEX IF EXISTS deployment_rollbacks_requested_by_idx;
DROP INDEX IF EXISTS deployment_rollbacks_target_idx;
DROP INDEX IF EXISTS deployment_rollbacks_deployment_idx;
DROP INDEX IF EXISTS deployment_rollbacks_environment_idx;
DROP INDEX IF EXISTS deployment_rollbacks_project_idx;
DROP TABLE IF EXISTS deployment_rollbacks;

DROP INDEX IF EXISTS delivery_promotion_freeze_exceptions_granted_by_idx;
DROP INDEX IF EXISTS delivery_promotion_freeze_exceptions_promotion_idx;
DROP INDEX IF EXISTS delivery_promotion_freeze_exceptions_project_idx;
DROP TABLE IF EXISTS delivery_promotion_freeze_exceptions;

DROP INDEX IF EXISTS delivery_promotion_approvals_unique_idx;
DROP INDEX IF EXISTS delivery_promotion_approvals_approver_idx;
DROP INDEX IF EXISTS delivery_promotion_approvals_promotion_idx;
DROP INDEX IF EXISTS delivery_promotion_approvals_project_idx;
DROP TABLE IF EXISTS delivery_promotion_approvals;

DROP INDEX IF EXISTS delivery_promotions_executed_by_idx;
DROP INDEX IF EXISTS delivery_promotions_observed_deployment_idx;
DROP INDEX IF EXISTS delivery_promotions_requested_by_idx;
DROP INDEX IF EXISTS delivery_promotions_build_idx;
DROP INDEX IF EXISTS delivery_promotions_release_idx;
DROP INDEX IF EXISTS delivery_promotions_current_deployment_idx;
DROP INDEX IF EXISTS delivery_promotions_source_deployment_idx;
DROP INDEX IF EXISTS delivery_promotions_source_environment_idx;
DROP INDEX IF EXISTS delivery_promotions_target_idx;
DROP INDEX IF EXISTS delivery_promotions_project_idx;
DROP TABLE IF EXISTS delivery_promotions;

DROP INDEX IF EXISTS deployment_freeze_windows_created_by_idx;
DROP INDEX IF EXISTS deployment_freeze_windows_env_idx;
DROP INDEX IF EXISTS deployment_freeze_windows_project_idx;
DROP TABLE IF EXISTS deployment_freeze_windows;

ALTER TABLE environments
    DROP COLUMN IF EXISTS allow_self_approval;
ALTER TABLE environments
    DROP COLUMN IF EXISTS approver_roles;
ALTER TABLE environments
    DROP COLUMN IF EXISTS required_approvals;
