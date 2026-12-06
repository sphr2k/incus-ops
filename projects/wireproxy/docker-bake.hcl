group "default" {
  targets = ["image", "edge"]
}

target "image" {
  context   = "projects/wireproxy"
  target    = "runtime"
  platforms = ["linux/amd64", "linux/arm64"]
}

target "edge" {
  inherits = ["image"]
  target   = "edge"
}
