#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Collect upstream notice files from exact Go binary and OCI build inputs."""
import argparse
import gzip
import hashlib
import io
import json
import re
import subprocess
import tarfile
import urllib.parse
from pathlib import Path, PurePosixPath

NOTICE = re.compile(r"^(LICEN[CS]E|COPYING|NOTICE|PATENTS|COPYRIGHT)(?:[._-]|$)", re.I)
PRIMARY = re.compile(r"^(LICEN[CS]E|COPYING)(?:[._-]|$)", re.I)
BINARY_PATH = "github.com/sphr2k/incus-ops/cmd/incus-ops"
ROOTLESS = "github.com/rootless-containers/proto/go-proto"
ROOTLESS_SUBMODULE = "v0.0.0-20260207013450-f6ee952d53d9"
ROOTLESS_PARENT = "github.com/rootless-containers/proto@v0.1.4-0.20260207013450-f6ee952d53d9"
ROOTLESS_REV = "f6ee952d53d958e4583633302a7b3c1ae60b1adc"


def run_go(*args):
    return subprocess.check_output(["go", *args], text=True)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def json_records(text):
    decoder = json.JSONDecoder()
    while text.strip():
        text = text.lstrip()
        record, end = decoder.raw_decode(text)
        yield record
        text = text[end:]


def files(root, files_out, prefix):
    names = []
    for path in sorted(root.iterdir()):
        if path.is_file() and NOTICE.match(path.name):
            name = f"{prefix}/{path.name}"
            files_out[name] = path.read_bytes()
            names.append(name)
    return names


def go_source(path, version):
    escaped = re.sub(r"[A-Z]", lambda match: "!" + match[0].lower(), path)
    return f"https://proxy.golang.org/{urllib.parse.quote(escaped, safe='/!')}/@v/{version}.zip"


def collect_go(binary_paths, archive):
    builds = [json.loads(run_go("version", "-m", "-json", str(path))) for path in binary_paths]
    toolchain = json.loads(run_go("env", "-json", "GOVERSION", "GOROOT"))
    modules = {}
    binaries = {}
    for path, build in zip(binary_paths, builds):
        settings = {entry["Key"]: entry["Value"] for entry in build["Settings"]}
        if build["Path"] != BINARY_PATH or build["GoVersion"] != toolchain["GOVERSION"] or settings["GOOS"] != "linux":
            raise ValueError(f"{path.name} does not match the target or toolchain")
        arch = settings["GOARCH"]
        if arch in binaries:
            raise ValueError(f"duplicate architecture: {arch}")
        binaries[arch] = sha(path.read_bytes())
        for module in build["Deps"]:
            if module.get("Replace"):
                raise ValueError(f"source provenance for replaced module must be reviewed: {module['Path']}")
            key = module["Path"] + "@" + module["Version"]
            if key in modules and modules[key] != module:
                raise ValueError(f"different checksums for {key}")
            modules[key] = module
    if set(binaries) != {"amd64", "arm64"}:
        raise ValueError("the candidate requires Linux amd64 and arm64")
    fetched = {m["Path"] + "@" + m["Version"]: m for m in json_records(run_go("mod", "download", "-json", *sorted(modules)))}
    result = []
    for name, module in sorted(modules.items()):
        download = fetched[name]
        if download.get("Error") or download.get("Sum") != module.get("Sum") or not module.get("Sum"):
            raise ValueError(f"source module checksum mismatch: {name}")
        notices = files(Path(download["Dir"]), archive, "go-modules/" + name)
        record = {"module": name, "checksum": module["Sum"], "source": go_source(module["Path"], module["Version"])}
        if not any(PRIMARY.match(PurePosixPath(item).name) for item in notices):
            if (module["Path"], module["Version"]) != (ROOTLESS, ROOTLESS_SUBMODULE):
                raise ValueError(f"unreviewed module without upstream license text: {name}")
            parent = json.loads(run_go("mod", "download", "-json", ROOTLESS_PARENT))
            if parent["Origin"]["Hash"] != ROOTLESS_REV:
                raise ValueError("parent repository does not match the nested module revision")
            notices += files(Path(parent["Dir"]), archive, "go-modules/" + name + "/parent")
            record["licenseSource"] = f"https://github.com/rootless-containers/proto/blob/{ROOTLESS_REV}/COPYING"
        if not any(PRIMARY.match(PurePosixPath(item).name) for item in notices):
            raise ValueError(f"missing license text: {name}")
        record["noticeFiles"] = notices
        result.append(record)
    runtime = toolchain["GOVERSION"]
    return {
        "binaries": binaries,
        "modules": result,
        "toolchain": {"version": runtime, "source": f"https://go.dev/dl/{runtime}.src.tar.gz",
                      "noticeFiles": files(Path(toolchain["GOROOT"]), archive, "go-toolchain/" + runtime)},
    }


def collect_oci(layout, binaries, archive):
    def blob(descriptor):
        method, checksum = descriptor["digest"].split(":", 1)
        if method != "sha256" or not re.fullmatch(r"[a-f0-9]{64}", checksum):
            raise ValueError("unexpected OCI digest")
        data = (layout / "blobs" / method / checksum).read_bytes()
        if sha(data) != checksum or len(data) != descriptor["size"]:
            raise ValueError(f"corrupt OCI blob: {checksum}")
        return data

    platforms = {}
    def inspect(descriptor):
        manifest = json.loads(blob(descriptor))
        if "manifests" in manifest:
            for child in manifest["manifests"]:
                inspect(child)
            return
        config = json.loads(blob(manifest["config"]))
        arch = config["architecture"]
        if config["os"] != "linux" or arch not in binaries or arch in platforms:
            raise ValueError("unexpected OCI platform")
        entrypoint = config["config"]["Entrypoint"][0].lstrip("/")
        packages, sources, verified_binary = {}, {}, False
        for layer in manifest["layers"]:
            with tarfile.open(fileobj=io.BytesIO(blob(layer)), mode="r:*") as stream:
                for member in stream:
                    path = member.name.removeprefix("./").lstrip("/")
                    if path == entrypoint and member.isfile():
                        if sha(stream.extractfile(member).read()) != binaries[arch]:
                            raise ValueError(f"OCI entrypoint differs from the {arch} binary")
                        verified_binary = True
                    if not member.isfile() or not re.fullmatch(r"var/lib/db/sbom/[^/]+\.spdx\.json", path):
                        continue
                    data = stream.extractfile(member).read()
                    archive[f"oci-base/{arch}/{PurePosixPath(path).name}"] = data
                    for package in json.loads(data)["packages"]:
                        name = package["name"]
                        node = package["SPDXID"]
                        license_id = package.get("licenseDeclared")
                        if node.startswith("SPDXRef-Package-apk-") and license_id and not license_id.startswith("("):
                            packages[name] = {
                                "name": name, "version": package["versionInfo"], "declaredLicense": license_id,
                            }
                        if node.startswith("SPDXRef-Package-Source-"):
                            sources[name] = {"name": name, "declaredLicense": license_id, "version": package["versionInfo"],
                                             "download": package["downloadLocation"], "externalRefs": package.get("externalRefs", [])}
        if not verified_binary or not packages:
            raise ValueError(f"missing {arch} entrypoint or base package records")
        platforms[arch] = {"packages": sorted(packages.values(), key=lambda item: item["name"]),
                           "sources": sorted(sources.values(), key=lambda item: item["name"])}
    layout_index = json.loads((layout / "index.json").read_bytes())["manifests"]
    if len(layout_index) != 1:
        raise ValueError("expected one candidate image index")
    inspect(layout_index[0])
    if set(platforms) != set(binaries):
        raise ValueError("OCI index has no matching platform")
    return platforms


def write_archive(output, content):
    with output.open("wb") as file, gzip.GzipFile(fileobj=file, mode="wb", filename="", mtime=0) as compressed:
        with tarfile.open(fileobj=compressed, mode="w") as archive:
            for path, data in sorted(content.items()):
                entry = tarfile.TarInfo(path)
                entry.mtime, entry.mode, entry.size = 0, 0o644, len(data)
                archive.addfile(entry, io.BytesIO(data))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, action="append", required=True)
    parser.add_argument("--oci-layout", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    archive = {}
    inventory = collect_go(args.binary, archive)
    binaries = inventory.pop("binaries")
    base_image = re.search(
        r"^defaultBaseImage:\s*(\S+)\s*$", Path(".ko.yaml").read_text(), re.M
    )
    if not base_image or not re.fullmatch(r".+@sha256:[a-f0-9]{64}", base_image[1]):
        raise ValueError("the ko base image must be pinned by digest")
    inventory["projectLicense"] = "Apache-2.0"
    inventory["ociBase"] = {
        "image": base_image[1],
        "platforms": collect_oci(args.oci_layout, binaries, archive),
    }
    archive["manifest.json"] = (json.dumps(inventory, sort_keys=True, indent=2) + "\n").encode()
    archive["LICENSE"] = Path("LICENSE").read_bytes()
    archive["README.txt"] = (
        "incus-ops is licensed under Apache-2.0. See LICENSE.\n"
        "go-modules and go-toolchain contain upstream license and notice files.\n"
        "manifest.json lists exact upstream sources for Go modules and the toolchain.\n"
        "oci-base preserves the SPDX files provided with the pinned base image.\n"
    ).encode()
    write_archive(args.out, archive)
    print(f"{len(inventory['modules'])} linked Go modules, {len(inventory['ociBase']['platforms'])} OCI platforms, {len(archive)} files")
    print(f"sha256:{sha(args.out.read_bytes())}")


if __name__ == "__main__":
    main()
