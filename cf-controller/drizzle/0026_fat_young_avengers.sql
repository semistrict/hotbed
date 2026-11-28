CREATE TABLE `cloud_nodes` (
	`hostname` text PRIMARY KEY NOT NULL,
	`state` text NOT NULL,
	`join_token_id` text NOT NULL,
	`node_id` text DEFAULT '' NOT NULL,
	`created_at` integer NOT NULL,
	`doc` text NOT NULL
);
--> statement-breakpoint
CREATE INDEX `cloud_nodes_state` ON `cloud_nodes` (`state`);--> statement-breakpoint
CREATE INDEX `cloud_nodes_join_token` ON `cloud_nodes` (`join_token_id`);--> statement-breakpoint
CREATE TABLE `cloud_secrets` (
	`name` text PRIMARY KEY NOT NULL,
	`value` text NOT NULL,
	`updated_at` integer NOT NULL,
	`updated_by` text NOT NULL
);
