CREATE TABLE `workspace_snapshots` (
	`id` text PRIMARY KEY NOT NULL,
	`name` text DEFAULT '' NOT NULL,
	`project` text DEFAULT '' NOT NULL,
	`workspace_id` text DEFAULT '' NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`node_id` text DEFAULT '' NOT NULL,
	`tenant` text NOT NULL,
	`cell` text NOT NULL,
	`version` text NOT NULL,
	`arch` text NOT NULL,
	`runtime` text NOT NULL,
	`created_at` integer NOT NULL,
	`deleted_at` integer,
	`doc` text NOT NULL
);
--> statement-breakpoint
CREATE INDEX `workspace_snapshots_project` ON `workspace_snapshots` (`project`,`created_at`);--> statement-breakpoint
CREATE INDEX `workspace_snapshots_workspace` ON `workspace_snapshots` (`workspace_id`,`created_at`);--> statement-breakpoint
CREATE INDEX `workspace_snapshots_cell` ON `workspace_snapshots` (`tenant`,`cell`);--> statement-breakpoint
CREATE INDEX `workspace_snapshots_deleted` ON `workspace_snapshots` (`deleted_at`) WHERE "workspace_snapshots"."deleted_at" IS NOT NULL;