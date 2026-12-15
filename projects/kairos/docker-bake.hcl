target "image" {
  context   = "projects/kairos"
  target    = "incus"
  platforms = ["linux/amd64", "linux/arm64"]
}

target "ingress" {
  inherits = ["image"]
  target   = "ingress"
  platforms = ["linux/amd64"]
}
