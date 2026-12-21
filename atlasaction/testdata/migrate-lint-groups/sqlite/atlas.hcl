// The repository in Atlas Cloud has no migration files, so the lint checks all of them.
// The files after the first break the naming policy and the custom rule, and drop
// objects, and the comment lists their findings by file, the failed files first.
env "test" {
  dev = "sqlite://dev?mode=memory"
  lint {
    naming {
      match   = "^[a-z]+(_[a-z]+)*$"
      message = "must be lowercase snake_case"
    }
    rule "hcl" "table-policies" {
      src   = ["schema.rule.hcl"]
      error = true
    }
  }
}
