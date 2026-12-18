ALTER TABLE `projects` ADD `board_threads_count` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
-- Backfill live thread counts while board_messages_live_roots still exists (#16598).
UPDATE `projects`
SET `board_threads_count` = (
	SELECT COUNT(*) FROM `board_messages` INDEXED BY `board_messages_live_roots`
	WHERE `project_id` = `projects`.`id` AND `re` IS NULL AND `deleted` = 0
);--> statement-breakpoint
CREATE TRIGGER `board_messages_live_roots_ai`
AFTER INSERT ON `board_messages`
WHEN NEW.`re` IS NULL AND NEW.`deleted` = 0
BEGIN
	UPDATE `projects` SET `board_threads_count` = `board_threads_count` + 1 WHERE `id` = NEW.`project_id`;
END;--> statement-breakpoint
CREATE TRIGGER `board_messages_live_roots_ad`
AFTER DELETE ON `board_messages`
WHEN OLD.`re` IS NULL AND OLD.`deleted` = 0
BEGIN
	UPDATE `projects` SET `board_threads_count` = `board_threads_count` - 1 WHERE `id` = OLD.`project_id`;
END;--> statement-breakpoint
CREATE TRIGGER `board_messages_live_roots_au_dec`
AFTER UPDATE OF `project_id`, `re`, `deleted` ON `board_messages`
WHEN OLD.`re` IS NULL AND OLD.`deleted` = 0
	AND (NEW.`re` IS NOT NULL OR NEW.`deleted` != 0 OR NEW.`project_id` != OLD.`project_id`)
BEGIN
	UPDATE `projects` SET `board_threads_count` = `board_threads_count` - 1 WHERE `id` = OLD.`project_id`;
END;--> statement-breakpoint
CREATE TRIGGER `board_messages_live_roots_au_inc`
AFTER UPDATE OF `project_id`, `re`, `deleted` ON `board_messages`
WHEN NEW.`re` IS NULL AND NEW.`deleted` = 0
	AND (OLD.`re` IS NOT NULL OR OLD.`deleted` != 0 OR NEW.`project_id` != OLD.`project_id`)
BEGIN
	UPDATE `projects` SET `board_threads_count` = `board_threads_count` + 1 WHERE `id` = NEW.`project_id`;
END;--> statement-breakpoint
DROP INDEX `board_messages_live_roots`;