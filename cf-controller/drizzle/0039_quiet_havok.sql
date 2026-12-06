DROP TABLE `events`;--> statement-breakpoint
DROP TABLE `samples`;--> statement-breakpoint
CREATE INDEX `board_messages_live_roots` ON `board_messages` (`project_id`) WHERE "board_messages"."re" IS NULL AND "board_messages"."deleted" = 0;--> statement-breakpoint
CREATE INDEX `board_messages_open_tasks` ON `board_messages` (`project_id`,`task_state`,`task_lease_until`) WHERE "board_messages"."re" IS NULL AND "board_messages"."deleted" = 0 AND "board_messages"."has_task" = 1 AND "board_messages"."task_state" IN ('waiting','ready','claimed','blocked');--> statement-breakpoint
CREATE INDEX `node_state_kind_id` ON `node_state` (`kind`,`id`);--> statement-breakpoint
CREATE INDEX `review_findings_open` ON `review_findings` (`review_id`) WHERE CASE WHEN json_valid("review_findings"."doc") THEN COALESCE(json_extract("review_findings"."doc", '$.decision'), 'FINDING_DECISION_OPEN') ELSE '' END IN ('FINDING_DECISION_OPEN', 'FINDING_DECISION_UNSPECIFIED');--> statement-breakpoint
CREATE INDEX `sessions_ended` ON `sessions` (`ended_at`);