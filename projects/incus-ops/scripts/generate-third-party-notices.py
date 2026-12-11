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
BINARY_PREFIX = "github.com/sphr2k/incus-ops/cmd/"
BINARIES = {"incus-ops", "incus-ops-runtime", "incus-ops-init"}
PLATFORMS = {"amd64", "arm64"}
ROOTLESS = "github.com/rootless-containers/proto/go-proto"
ROOTLESS_SUBMODULE = "v0.0.0-20260207013450-f6ee952d53d9"
ROOTLESS_PARENT = "github.com/rootless-containers/proto@v0.1.4-0.20260207013450-f6ee952d53d9"
ROOTLESS_REV = "f6ee952d53d958e4583633302a7b3c1ae60b1adc"
ESO_REPLACEMENT = "./third_party/eso-doppler"
EXTERNAL_DNS_REPLACEMENT = "./third_party/external-dns-cloudflare"
EXTERNAL_DNS_PATCH = "sigs.k8s.io/external-dns/incus-ops-cloudflare@v0.0.0"
EXTERNAL_DNS_UPSTREAM = "sigs.k8s.io/external-dns@v0.24.0"
CERT_MANAGER_REPLACEMENT = "./third_party/cert-manager-pki"
CERT_MANAGER_PATCH = "github.com/cert-manager/cert-manager/incus-ops-pki@v0.0.0"
CERT_MANAGER_UPSTREAM = "github.com/cert-manager/cert-manager@v1.21.3"
CERT_MANAGER_COMMIT = "925c22283de556172d48d96a165dc2fa27f7a6ff"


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
    generated = collect_generated(archive)
    external_dns = collect_external_dns_patch(archive)
    cert_manager = collect_cert_manager_copy(archive)
    replacements = {
        generated["module"]: ESO_REPLACEMENT,
        external_dns["module"]: EXTERNAL_DNS_REPLACEMENT,
        cert_manager["module"]: CERT_MANAGER_REPLACEMENT,
    }
    generated_arches = {key: set() for key in replacements}
    for path, build in zip(binary_paths, builds):
        settings = {entry["Key"]: entry["Value"] for entry in build["Settings"]}
        target = build["Path"].removeprefix(BINARY_PREFIX)
        if target not in BINARIES or build["GoVersion"] != toolchain["GOVERSION"] or settings["GOOS"] != "linux":
            raise ValueError(f"{path.name} does not match the target or toolchain")
        arch = settings["GOARCH"]
        by_target = binaries.setdefault(arch, {})
        if target in by_target:
            raise ValueError(f"duplicate {arch} target: {target}")
        by_target[target] = sha(path.read_bytes())
        for module in build["Deps"]:
            key = module["Path"] + "@" + module["Version"]
            if replacement := module.get("Replace"):
                if replacements.get(key) != replacement["Path"]:
                    raise ValueError(f"source provenance for replaced module must be reviewed: {key}")
                generated_arches[key].add(arch)
                continue
            if key in modules and modules[key] != module:
                raise ValueError(f"different checksums for {key}")
            modules[key] = module
    if set(binaries) != PLATFORMS or any(set(targets) != BINARIES for targets in binaries.values()):
        raise ValueError("expected all three Linux executables on amd64 and arm64")
    if any(arches != PLATFORMS for arches in generated_arches.values()):
        raise ValueError("both platforms must carry notices for the generated Go adapters")
    result = collect_modules(modules, archive)
    runtime = toolchain["GOVERSION"]
    return {
        "binaries": binaries,
        "modules": result,
        "generatedSources": [generated, external_dns, cert_manager],
        "toolchain": {"version": runtime, "source": f"https://go.dev/dl/{runtime}.src.tar.gz",
                      "noticeFiles": files(Path(toolchain["GOROOT"]), archive, "go-toolchain/" + runtime)},
    }


def collect_modules(modules, archive):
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
    return result


def collect_generated(archive):
    root = Path(ESO_REPLACEMENT)
    path = root / "client/client.go"
    data = path.read_bytes()
    source = re.search(rb"^// Upstream: (https://[^\s]+)$", data, re.M)
    module = re.search(rb"^// Upstream module: (github\.com/external-secrets/external-secrets/providers/v1/doppler@\S+)$", data, re.M)
    source_sha = re.search(rb"^// Upstream SHA-256: ([a-f0-9]{64})$", data, re.M)
    license_header = re.search(rb"^/\*\n(Copyright .*?)\*/", data, re.M | re.S)
    if not all((source, module, source_sha, license_header)):
        raise ValueError(f"{path} lacks its upstream source or copyright")
    prefix = "generated-sources/external-secrets-doppler/"
    notice, license_file = prefix + "NOTICE", prefix + "LICENSE"
    archive[notice] = source[1] + b"\n\n" + license_header[1].strip() + b"\n"
    archive[license_file] = (root / "LICENSE").read_bytes()
    return {"path": path.as_posix(), "module": module[1].decode(),
            "source": source[1].decode(), "sourceSHA256": source_sha[1].decode(),
            "sha256": sha(data), "noticeFiles": [notice, license_file]}



def collect_external_dns_patch(archive):
    root = Path(EXTERNAL_DNS_REPLACEMENT)
    module, version = EXTERNAL_DNS_UPSTREAM.split("@", 1)
    source = go_source(module, version)
    prefix = "generated-sources/external-dns-cloudflare/"
    notice, license_file = prefix + "NOTICE", prefix + "LICENSE"
    archive[notice] = (source + "\n").encode()
    archive[license_file] = (root / "LICENSE").read_bytes()
    checksums = {}
    for path in sorted(root.glob("*.go")):
        data = path.read_bytes()
        header = f"// Code generated by cloudflaregen from {EXTERNAL_DNS_UPSTREAM}; DO NOT EDIT."
        if not data.startswith(header.encode()):
            raise ValueError(f"{path} lacks its reviewed upstream source")
        checksums[path.as_posix()] = sha(data)
    if len(checksums) != 5:
        raise ValueError("unexpected generated Cloudflare provider source files")
    return {"path": root.as_posix(), "module": EXTERNAL_DNS_PATCH, "source": source,
            "sourceFiles": checksums, "noticeFiles": [notice, license_file]}

def collect_cert_manager_copy(archive):
    root = Path(CERT_MANAGER_REPLACEMENT)
    module, version = CERT_MANAGER_UPSTREAM.split("@", 1)
    source = go_source(module, version)
    prefix = "generated-sources/cert-manager-pki/"
    notice, license_file = prefix + "NOTICE", prefix + "LICENSE"
    archive[notice] = (root / "NOTICE").read_bytes() + f"\n{source}\n".encode()
    archive[license_file] = (root / "LICENSE").read_bytes()
    checksums = {}
    header = re.compile(rf"^// Copied from {re.escape(CERT_MANAGER_UPSTREAM)} \({CERT_MANAGER_COMMIT}\) "
                        r"(\S+\.go); (unmodified|modified, see README\.md)\.\n\n/\*\nCopyright ")
    for path in sorted(root.rglob("*.go")):
        data = path.read_bytes().decode()
        match = header.match(data)
        if not match or match[1] != path.relative_to(root).as_posix():
            raise ValueError(f"{path} lacks its upstream source or copyright")
        checksums[path.as_posix()] = sha(data.encode())
    if len(checksums) != 14:
        raise ValueError("unexpected copied cert-manager source files")
    return {"path": root.as_posix(), "module": CERT_MANAGER_PATCH, "source": source,
            "sourceFiles": checksums, "noticeFiles": [notice, license_file]}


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
        if config["config"]["Entrypoint"] != ["/ko-app/incus-ops-runtime"]:
            raise ValueError(f"unexpected {arch} management entrypoint")
        expected = {
            "ko-app/incus-ops": binaries[arch]["incus-ops-runtime"],
            "ko-app/incus-ops-runtime": binaries[arch]["incus-ops-runtime"],
            "ko-app/incus-ops-init": binaries[arch]["incus-ops-init"],
        }
        packages, sources, verified = {}, {}, set()
        for layer in manifest["layers"]:
            with tarfile.open(fileobj=io.BytesIO(blob(layer)), mode="r:*") as stream:
                for member in stream:
                    path = member.name.removeprefix("./").lstrip("/")
                    if path in expected:
                        if not (member.isfile() or member.islnk()) or sha(stream.extractfile(member).read()) != expected[path]:
                            raise ValueError(f"{path} differs from the {arch} build")
                        verified.add(path)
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
        if verified != set(expected) or not packages:
            raise ValueError(f"missing {arch} executable or base package records")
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
        r"^FROM (\S+@sha256:[a-f0-9]{64})\s*$", Path("Dockerfile.management").read_text(), re.M
    )
    if not base_image:
        raise ValueError("missing pinned management base image")
    inventory["projectLicense"] = "Apache-2.0"
    inventory["ociBase"] = {
        "image": base_image[1],
        "platforms": collect_oci(args.oci_layout, binaries, archive),
    }
    archive["manifest.json"] = (json.dumps(inventory, sort_keys=True, indent=2) + "\n").encode()
    archive["LICENSE"] = Path("../../LICENSE").read_bytes()
    archive["README.txt"] = (
        "incus-ops is licensed under Apache-2.0. See LICENSE.\n"
        "go-modules, go-toolchain and generated-sources contain upstream notices.\n"
        "manifest.json lists exact upstream sources for Go modules and the toolchain.\n"
        "oci-base preserves the SPDX files from the inspected OCI layers.\n"
    ).encode()
    write_archive(args.out, archive)
    print(f"{len(inventory['modules'])} linked Go modules, {len(inventory['ociBase']['platforms'])} OCI platforms, {len(archive)} files")
    print(f"sha256:{sha(args.out.read_bytes())}")


if __name__ == "__main__":
    main()
