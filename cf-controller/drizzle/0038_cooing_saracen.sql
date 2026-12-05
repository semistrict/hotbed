ALTER TABLE `memories` ADD `agent_id` integer REFERENCES persistent_agents(id);--> statement-breakpoint
CREATE INDEX `memories_agent_state` ON `memories` (`agent_id`,`state`,`rank`,`updated_at`);