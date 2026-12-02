CREATE TABLE `workspace_captures` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text DEFAULT '' NOT NULL,
	`workspace_id` text DEFAULT '' NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`node_id` text DEFAULT '' NOT NULL,
	`tenant` text DEFAULT '0' NOT NULL,
	`cell` text DEFAULT '0' NOT NULL,
	`arch` text DEFAULT '' NOT NULL,
	`runtime` text DEFAULT '' NOT NULL,
	`created_at` integer NOT NULL,
	`updated_at` integer NOT NULL,
	`deleted_at` integer,
	`doc` text NOT NULL
);
--> statement-breakpoint
CREATE INDEX `workspace_captures_project` ON `workspace_captures` (`project`,`updated_at`);--> statement-breakpoint
CREATE INDEX `workspace_captures_workspace` ON `workspace_captures` (`workspace_id`);--> statement-breakpoint
CREATE INDEX `workspace_captures_cell` ON `workspace_captures` (`tenant`,`cell`);--> statement-breakpoint
CREATE INDEX `workspace_captures_deleted` ON `workspace_captures` (`deleted_at`) WHERE "workspace_captures"."deleted_at" IS NOT NULL;