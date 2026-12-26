CREATE INDEX `reviews_requested_at` ON `reviews` (`requested_at`,`id`);--> statement-breakpoint
CREATE INDEX `reviews_project_requested_at` ON `reviews` (`project_id`,`requested_at`,`id`);--> statement-breakpoint
CREATE INDEX `reviews_state_requested_at` ON `reviews` (`state`,`requested_at`,`id`);--> statement-breakpoint
CREATE INDEX `reviews_project_state_requested_at` ON `reviews` (`project_id`,`state`,`requested_at`,`id`);