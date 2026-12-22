// The repository in Atlas Cloud has no migration files, so the lint checks all of them.
// The files after the first take locks, rewrite tables and drop objects, and the
// comment lists their findings by file, the failed file first.
env "test" {
  dev = "docker://postgres/17/dev?search_path=public"
}
