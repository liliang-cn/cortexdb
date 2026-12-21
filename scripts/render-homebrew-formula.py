#!/usr/bin/env python3
"""Render Formula/cortexdb.rb for liliang-cn/homebrew-tap from release .sha256 files.

Usage:
  python3 scripts/render-homebrew-formula.py <version-without-v> <sha256-dir> <output-path>
"""
from pathlib import Path
import re
import sys


REQUIRED = {
    "darwin_arm64_cli": "cortexdb-darwin-arm64.sha256",
    "darwin_arm64_mcp": "cortexdb-mcp-darwin-arm64.sha256",
    "darwin_arm64_grpc": "cortexdb-grpc_darwin_arm64.tar.gz.sha256",
    "darwin_amd64_cli": "cortexdb-darwin-amd64.sha256",
    "darwin_amd64_mcp": "cortexdb-mcp-darwin-amd64.sha256",
    "darwin_amd64_grpc": "cortexdb-grpc_darwin_amd64.tar.gz.sha256",
    "linux_arm64_cli": "cortexdb-linux-arm64.sha256",
    "linux_arm64_mcp": "cortexdb-mcp-linux-arm64.sha256",
    "linux_arm64_grpc": "cortexdb-grpc_linux_arm64.tar.gz.sha256",
    "linux_amd64_cli": "cortexdb-linux-amd64.sha256",
    "linux_amd64_mcp": "cortexdb-mcp-linux-amd64.sha256",
    "linux_amd64_grpc": "cortexdb-grpc_linux_amd64.tar.gz.sha256",
}

TEMPLATE = """class Cortexdb < Formula
  desc "Local-first AI memory, vector search, RAG, and RDF/SPARQL knowledge graph in one SQLite file"
  homepage "https://github.com/liliang-cn/cortexdb"
  version "{ver}"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-darwin-arm64", using: :nounzip
      sha256 "{darwin_arm64_cli}"

      resource "cortexdb-mcp-stdio" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-mcp-darwin-arm64", using: :nounzip
        sha256 "{darwin_arm64_mcp}"
      end

      resource "cortexdb-grpc" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-grpc_darwin_arm64.tar.gz"
        sha256 "{darwin_arm64_grpc}"
      end
    end

    on_intel do
      url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-darwin-amd64", using: :nounzip
      sha256 "{darwin_amd64_cli}"

      resource "cortexdb-mcp-stdio" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-mcp-darwin-amd64", using: :nounzip
        sha256 "{darwin_amd64_mcp}"
      end

      resource "cortexdb-grpc" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-grpc_darwin_amd64.tar.gz"
        sha256 "{darwin_amd64_grpc}"
      end
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-linux-arm64", using: :nounzip
      sha256 "{linux_arm64_cli}"

      resource "cortexdb-mcp-stdio" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-mcp-linux-arm64", using: :nounzip
        sha256 "{linux_arm64_mcp}"
      end

      resource "cortexdb-grpc" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-grpc_linux_arm64.tar.gz"
        sha256 "{linux_arm64_grpc}"
      end
    end

    on_intel do
      url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-linux-amd64", using: :nounzip
      sha256 "{linux_amd64_cli}"

      resource "cortexdb-mcp-stdio" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-mcp-linux-amd64", using: :nounzip
        sha256 "{linux_amd64_mcp}"
      end

      resource "cortexdb-grpc" do
        url "https://github.com/liliang-cn/cortexdb/releases/download/v{ver}/cortexdb-grpc_linux_amd64.tar.gz"
        sha256 "{linux_amd64_grpc}"
      end
    end
  end

  def install
    os = OS.mac? ? "darwin" : "linux"
    arch = Hardware::CPU.arm? ? "arm64" : "amd64"
    bin.install "cortexdb-#{{os}}-#{{arch}}" => "cortexdb"
    resource("cortexdb-mcp-stdio").stage do
      bin.install "cortexdb-mcp-#{{os}}-#{{arch}}" => "cortexdb-mcp-stdio"
    end
    resource("cortexdb-grpc").stage do
      bin.install "cortexdb-grpc"
    end
  end

  test do
    assert_match version.to_s, shell_output("#{{bin}}/cortexdb --version")
    assert_match version.to_s, shell_output("#{{bin}}/cortexdb-mcp-stdio --version")
    assert_match version.to_s, shell_output("#{{bin}}/cortexdb-grpc -version")
  end
end
"""


def read_sha256(path: Path) -> str:
    text = path.read_text(encoding="utf-8").strip()
    digest = text.split()[0].lower()
    if not re.fullmatch(r"[0-9a-f]{64}", digest):
        raise SystemExit(f"invalid sha256 in {path}: {text!r}")
    return digest


def main() -> None:
    if len(sys.argv) != 4:
        raise SystemExit(
            "usage: render-homebrew-formula.py <version> <sha256-dir> <output-path>"
        )
    ver = sys.argv[1].lstrip("v")
    sha_dir = Path(sys.argv[2])
    out_path = Path(sys.argv[3])

    values = {"ver": ver}
    for key, filename in REQUIRED.items():
        p = sha_dir / filename
        if not p.is_file():
            raise SystemExit(f"missing checksum file: {p}")
        values[key] = read_sha256(p)

    rendered = TEMPLATE.format(**values)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(rendered, encoding="utf-8")


if __name__ == "__main__":
    main()
