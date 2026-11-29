CREATE TABLE `project_setups` (
	`project_id` integer NOT NULL,
	`revision` integer NOT NULL,
	`setup` text NOT NULL,
	`at` integer NOT NULL,
	PRIMARY KEY(`project_id`, `revision`),
	FOREIGN KEY (`project_id`) REFERENCES `projects`(`id`) ON UPDATE no action ON DELETE no action
);
--> statement-breakpoint
-- Earlier revisions were never kept: only each project's current one is known.
INSERT INTO `project_setups` (`project_id`, `revision`, `setup`, `at`) SELECT `id`, CAST(COALESCE(json_extract(`setup`, '$.setupRevision'), 0) AS INTEGER), `setup`, `created_at` FROM `projects`;
