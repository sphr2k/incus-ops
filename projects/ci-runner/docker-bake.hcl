group "default" {
  targets = ["image"]
}

target "image" {
  context   = "projects/ci-runner"
  target    = "runtime"
  platforms = ["linux/amd64", "linux/arm64"]
}
