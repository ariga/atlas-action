-- Create "users" table
CREATE TABLE "users" (
  "id" bigserial NOT NULL,
  "email" text NOT NULL,
  "name" text NULL,
  "created_at" timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY ("id")
);
-- Create "products" table
CREATE TABLE "products" (
  "id" bigserial NOT NULL,
  "sku" text NOT NULL,
  "title" text NOT NULL,
  "price_cents" integer NOT NULL,
  PRIMARY KEY ("id")
);
-- Create "orders" table
CREATE TABLE "orders" (
  "id" bigserial NOT NULL,
  "user_id" bigint NOT NULL,
  "total_cents" integer NOT NULL,
  "status" text NULL,
  PRIMARY KEY ("id")
);
-- Create "carts" table
CREATE TABLE "carts" (
  "id" bigserial NOT NULL,
  "user_id" bigint NOT NULL,
  "payload" jsonb NULL,
  PRIMARY KEY ("id")
);
-- Create enum type "mood"
CREATE TYPE "mood" AS ENUM ('happy', 'ok', 'sad');
-- Create "reviews" table
CREATE TABLE "reviews" (
  "id" bigserial NOT NULL,
  "product_id" bigint NOT NULL,
  "mood" "mood" NOT NULL,
  PRIMARY KEY ("id")
);
