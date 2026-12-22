predicate "table" "has_pk" {
  primary_key {
    condition = self != null
  }
}

rule "schema" "primary-key-required" {
  description = "Every table must have a primary key"
  table {
    assert {
      predicate = predicate.table.has_pk
      message   = "Table ${self.name} must have a primary key"
    }
  }
}
