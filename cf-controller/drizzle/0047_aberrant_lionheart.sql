CREATE TABLE `review_batches` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`review_id` integer NOT NULL,
	`created_at` integer NOT NULL,
	`doc` text NOT NULL,
	FOREIGN KEY (`review_id`) REFERENCES `reviews`(`id`) ON UPDATE no action ON DELETE no action
);
--> statement-breakpoint
CREATE INDEX `review_batches_created_at` ON `review_batches` (`created_at`);--> statement-breakpoint
CREATE INDEX `review_batches_review` ON `review_batches` (`review_id`,`id`);