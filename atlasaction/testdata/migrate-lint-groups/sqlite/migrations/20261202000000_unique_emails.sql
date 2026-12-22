-- Sign-in looks users up by email.
CREATE UNIQUE INDEX `users_email` ON `users` (`email`);
-- The storefront calls it the product name.
ALTER TABLE `products` RENAME COLUMN `title` TO `name`;
