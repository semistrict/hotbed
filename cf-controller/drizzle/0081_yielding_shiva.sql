CREATE TABLE `review_threads` (
	`t3code_thread_id` text NOT NULL,
	`review_id` integer NOT NULL,
	PRIMARY KEY(`t3code_thread_id`, `review_id`),
	FOREIGN KEY (`review_id`) REFERENCES `reviews`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `review_threads_review` ON `review_threads` (`review_id`);--> statement-breakpoint
ALTER TABLE `reviews` ADD `repo` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `reviews` ADD `branch` text DEFAULT '' NOT NULL;--> statement-breakpoint
CREATE INDEX `reviews_repo_branch_requested_at` ON `reviews` (`repo`,`branch`,`requested_at`,`id`);--> statement-breakpoint
UPDATE `reviews`
SET `repo` = COALESCE(json_extract(`doc`, '$.repo'), ''),
    `branch` = COALESCE(json_extract(`doc`, '$.branch'), '')
WHERE json_valid(`doc`);--> statement-breakpoint
INSERT OR IGNORE INTO `review_threads` (`t3code_thread_id`, `review_id`)
SELECT json_extract(`doc`, '$.requested.t3codeThreadId'), `id`
FROM `reviews`
WHERE json_valid(`doc`) AND COALESCE(json_extract(`doc`, '$.requested.t3codeThreadId'), '') != '';--> statement-breakpoint
INSERT OR IGNORE INTO `review_threads` (`t3code_thread_id`, `review_id`)
SELECT json_extract(`doc`, '$.implementer.t3codeThreadId'), `id`
FROM `reviews`
WHERE json_valid(`doc`) AND COALESCE(json_extract(`doc`, '$.implementer.t3codeThreadId'), '') != '';--> statement-breakpoint
INSERT OR IGNORE INTO `review_threads` (`t3code_thread_id`, `review_id`)
SELECT json_extract(`doc`, '$.started.t3codeThreadId'), `id`
FROM `reviews`
WHERE json_valid(`doc`) AND COALESCE(json_extract(`doc`, '$.started.t3codeThreadId'), '') != '';--> statement-breakpoint
INSERT OR IGNORE INTO `review_threads` (`t3code_thread_id`, `review_id`)
SELECT json_extract(rv.value, '$.t3codeThreadId'), r.`id`
FROM `reviews` r, json_each(r.`doc`, '$.reviewers') rv
WHERE json_valid(r.`doc`)
  AND json_type(r.`doc`, '$.reviewers') = 'array'
  AND COALESCE(json_extract(rv.value, '$.t3codeThreadId'), '') != '';
