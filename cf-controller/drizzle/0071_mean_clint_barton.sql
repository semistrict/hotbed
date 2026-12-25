CREATE TABLE `project_aliases` (
	`alias` text PRIMARY KEY NOT NULL,
	`project_id` integer NOT NULL,
	`created_at` integer NOT NULL,
	FOREIGN KEY (`project_id`) REFERENCES `projects`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `project_aliases_project` ON `project_aliases` (`project_id`);--> statement-breakpoint
CREATE TABLE `project_repo_aliases` (
	`remote` text PRIMARY KEY NOT NULL,
	`project_id` integer NOT NULL,
	`created_at` integer NOT NULL,
	FOREIGN KEY (`project_id`) REFERENCES `projects`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `project_repo_aliases_project` ON `project_repo_aliases` (`project_id`);