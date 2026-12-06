target "image" {
  context   = "projects/kairos"
  target    = "incus"
  platforms = ["linux/amd64"]
}

target "ingress" {
  inherits = ["image"]
  target   = "ingress"
}
