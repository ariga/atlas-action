-- Carts moved to the checkout service.
DROP TABLE "carts";
-- The storefront calls it the product name.
ALTER TABLE "products" RENAME COLUMN "title" TO "name";
-- Sign-in looks users up by email.
CREATE UNIQUE INDEX "users_email" ON "users" ("email");
-- Index built without blocking writes.
CREATE INDEX CONCURRENTLY "reviews_product" ON "reviews" ("product_id");
-- Names come from the identity service.
ALTER TABLE "users" DROP COLUMN "name";
