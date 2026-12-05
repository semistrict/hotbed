CREATE TABLE `agent_changes` (
	`seq` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`agent_id` integer NOT NULL,
	`what` text NOT NULL,
	`at` integer NOT NULL,
	`session` text NOT NULL,
	`host` text NOT NULL,
	`reason` text NOT NULL,
	`doc` text NOT NULL,
	FOREIGN KEY (`agent_id`) REFERENCES `persistent_agents`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `agent_changes_agent` ON `agent_changes` (`agent_id`,`seq`);--> statement-breakpoint
CREATE TABLE `agent_messages` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`agent_id` integer NOT NULL,
	`target_t3code_thread_id` text DEFAULT '' NOT NULL,
	`sender_session` text DEFAULT '' NOT NULL,
	`sender_t3code_thread_id` text DEFAULT '' NOT NULL,
	`sender_login` text DEFAULT '' NOT NULL,
	`body` text NOT NULL,
	`created_at` integer NOT NULL,
	`doc` text NOT NULL,
	FOREIGN KEY (`agent_id`) REFERENCES `persistent_agents`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `agent_messages_agent` ON `agent_messages` (`agent_id`,`id`);--> statement-breakpoint
CREATE INDEX `agent_messages_created` ON `agent_messages` (`created_at`);--> statement-breakpoint
CREATE TABLE `persistent_agents` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`project_id` integer,
	`slug` text NOT NULL,
	`name` text NOT NULL,
	`description` text NOT NULL,
	`avatar_seed` text DEFAULT '' NOT NULL,
	`t3code_thread_id` text DEFAULT '' NOT NULL,
	`t3code_thread_url` text DEFAULT '' NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`state` text NOT NULL,
	`rank` integer DEFAULT 0 NOT NULL,
	`created_at` integer NOT NULL,
	`updated_at` integer NOT NULL,
	`search_text` text DEFAULT '' NOT NULL,
	`doc` text NOT NULL,
	FOREIGN KEY (`project_id`) REFERENCES `projects`(`id`) ON UPDATE no action ON DELETE no action
);
--> statement-breakpoint
CREATE UNIQUE INDEX `persistent_agents_active_slug` ON `persistent_agents` (`slug`) WHERE "persistent_agents"."state" = 'PERSISTENT_AGENT_STATE_ACTIVE';--> statement-breakpoint
CREATE UNIQUE INDEX `persistent_agents_active_t3code_thread` ON `persistent_agents` (`t3code_thread_id`) WHERE "persistent_agents"."state" = 'PERSISTENT_AGENT_STATE_ACTIVE' AND "persistent_agents"."t3code_thread_id" != '';--> statement-breakpoint
CREATE INDEX `persistent_agents_state_rank` ON `persistent_agents` (`state`,`rank`,`updated_at`);--> statement-breakpoint
CREATE INDEX `persistent_agents_project` ON `persistent_agents` (`project_id`,`state`);