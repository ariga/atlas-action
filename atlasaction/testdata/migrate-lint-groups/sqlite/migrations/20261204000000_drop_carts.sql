-- Carts moved to the checkout service.
DROP TABLE `carts`;
-- Names come from the identity service.
ALTER TABLE `users` DROP COLUMN `name`;
