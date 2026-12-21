-- Find orders by user.
CREATE INDEX "orders_user_id" ON "orders" ("user_id");
-- Orders belong to users.
ALTER TABLE "orders" ADD CONSTRAINT "orders_user_fk" FOREIGN KEY ("user_id") REFERENCES "users" ("id");
-- Totals are never negative.
ALTER TABLE "orders" ADD CONSTRAINT "orders_total_check" CHECK ("total_cents" >= 0);
-- Every order has a status.
ALTER TABLE "orders" ALTER COLUMN "status" SET NOT NULL;
-- SKUs are unique.
ALTER TABLE "products" ADD CONSTRAINT "products_sku_key" UNIQUE ("sku");
