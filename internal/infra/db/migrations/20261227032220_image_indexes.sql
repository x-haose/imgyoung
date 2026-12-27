-- Create index "idx_images_created_at" to table: "images"
CREATE INDEX `idx_images_created_at` ON `images` (`created_at` DESC);
-- Create index "idx_images_user_created_at" to table: "images"
CREATE INDEX `idx_images_user_created_at` ON `images` (`user_id`, `created_at` DESC);
-- Create index "idx_images_access_count" to table: "images"
CREATE INDEX `idx_images_access_count` ON `images` (`access_count` DESC, `id`);
