group "default" {
  targets = ["image"]
}

target "image" {
  context    = "projects/asport"
  target     = "runtime"
  platforms  = ["linux/amd64", "linux/arm64"]
}
