-- Who changed what, and when.
CREATE TABLE `auditLog` (
  `actor_id` integer NOT NULL,
  `action` text NOT NULL,
  `at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- Sign-ins, kept for a month.
CREATE TABLE `login_events` (
  `user_id` integer NOT NULL,
  `at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP
);
