CREATE TABLE `falsim_rootfs_snapshots` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text NOT NULL,
	`name` text NOT NULL,
	`tenant` text DEFAULT '0' NOT NULL,
	`cell` text NOT NULL,
	`version` text NOT NULL,
	`size_bytes` integer DEFAULT 0 NOT NULL,
	`size_mib` integer DEFAULT 512 NOT NULL,
	`image_format` text DEFAULT 'ext4' NOT NULL,
	`root_hash` text DEFAULT '' NOT NULL,
	`manifest_sha256` text DEFAULT '' NOT NULL,
	`manifest_json` text DEFAULT '[]' NOT NULL,
	`base_snapshot_id` text DEFAULT '' NOT NULL,
	`file_count` integer DEFAULT 0 NOT NULL,
	`created_at` integer NOT NULL,
	`created_by` text DEFAULT '' NOT NULL,
	`deleted_at` integer
);
--> statement-breakpoint
CREATE INDEX `falsim_rootfs_proj_name` ON `falsim_rootfs_snapshots` (`project`,`name`,`created_at`);--> statement-breakpoint
CREATE INDEX `falsim_rootfs_created` ON `falsim_rootfs_snapshots` (`created_at`);--> statement-breakpoint
CREATE INDEX `falsim_rootfs_deleted` ON `falsim_rootfs_snapshots` (`deleted_at`);--> statement-breakpoint
CREATE TABLE `falsim_run_shards` (
	`run_id` text NOT NULL,
	`shard_index` integer NOT NULL,
	`shard_count` integer NOT NULL,
	`node_id` text NOT NULL,
	`hostname` text NOT NULL,
	`state` text DEFAULT 'queued' NOT NULL,
	`progress_json` text DEFAULT '' NOT NULL,
	`summary_json` text DEFAULT '' NOT NULL,
	`artifacts_json` text DEFAULT '[]' NOT NULL,
	`error` text DEFAULT '' NOT NULL,
	`started_at` integer,
	`finished_at` integer,
	PRIMARY KEY(`run_id`, `shard_index`),
	FOREIGN KEY (`run_id`) REFERENCES `falsim_runs`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `falsim_shards_node` ON `falsim_run_shards` (`node_id`,`state`);--> statement-breakpoint
CREATE TABLE `falsim_runs` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text DEFAULT '' NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`kind` text DEFAULT 'explore' NOT NULL,
	`state` text DEFAULT 'queued' NOT NULL,
	`spec_json` text NOT NULL,
	`options_json` text DEFAULT '{}' NOT NULL,
	`known_probes_json` text DEFAULT '[]' NOT NULL,
	`override_json` text DEFAULT '' NOT NULL,
	`shards_requested` integer DEFAULT 1 NOT NULL,
	`arch` text DEFAULT 'amd64' NOT NULL,
	`requested_node` text DEFAULT '' NOT NULL,
	`mem_bytes` integer DEFAULT 0 NOT NULL,
	`want_report_html` integer DEFAULT 0 NOT NULL,
	`want_repro` integer DEFAULT 0 NOT NULL,
	`progress_json` text DEFAULT '' NOT NULL,
	`summary_json` text DEFAULT '' NOT NULL,
	`artifacts_json` text DEFAULT '[]' NOT NULL,
	`error` text DEFAULT '' NOT NULL,
	`created_at` integer NOT NULL,
	`started_at` integer,
	`finished_at` integer,
	`created_by` text DEFAULT '' NOT NULL
);
--> statement-breakpoint
CREATE INDEX `falsim_runs_project` ON `falsim_runs` (`project`,`created_at`);--> statement-breakpoint
CREATE INDEX `falsim_runs_state` ON `falsim_runs` (`state`,`created_at`);