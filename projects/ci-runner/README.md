# Incus CI runner

This OCI image extends GitHub's Actions runner with the GitHub and Incus CLIs for jobs that read Incus state. It runs GitHub's runner script as the unprivileged `runner` user.

The deployment owns runner registration, the working directory, and any Incus remote configuration or credentials. Keep registration state writable and preserve it across image replacement. Keep client keys and server certificate pins outside the image. When configuring a persistent runner, use `config.sh --disableupdate` and update it through the OCI image. Mount state without hiding the packaged runner binaries.

Build the multi-platform OCI archive from the repository root:

```sh
docker buildx bake -f projects/ci-runner/docker-bake.hcl \
  --set image.output=type=oci,dest=ci-runner.tar
```

The [image workflow](../../.github/workflows/ci-runner.yml) runs the `--check-image` smoke check on both architectures and publishes the tested archive to GHCR.
