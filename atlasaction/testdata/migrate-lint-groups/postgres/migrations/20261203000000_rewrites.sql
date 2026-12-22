-- Prices grow beyond integer.
ALTER TABLE "products" ALTER COLUMN "price_cents" TYPE bigint;
-- A random public id for each user.
ALTER TABLE "users" ADD COLUMN "public_id" uuid NOT NULL DEFAULT gen_random_uuid();
-- A required currency.
ALTER TABLE "orders" ADD COLUMN "currency" text NOT NULL;
-- Sad is gone.
ALTER TYPE "mood" RENAME VALUE 'sad' TO 'meh';
