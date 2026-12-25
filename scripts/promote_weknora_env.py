#!/usr/bin/env python3
"""更新环境仓 WeKnora values 中的不可变镜像 tag。"""

from __future__ import annotations

import argparse
import re
from pathlib import Path


def update_image_tag(path: Path, component: str, tag: str) -> bool:
    """只更新指定顶层组件的 image.tag，缺块时失败而不是静默追加。"""
    lines = path.read_text(encoding="utf-8").splitlines(keepends=True)
    start = next((index for index, line in enumerate(lines) if line.rstrip() == f"{component}:"), None)
    if start is None:
        raise ValueError(f"{path}: 缺少 {component} 块")

    end = len(lines)
    for index in range(start + 1, len(lines)):
        if re.match(r"^[^\s#][^:]*:\s*$", lines[index]):
            end = index
            break

    image_start = next(
        (index for index in range(start + 1, end) if lines[index].rstrip() == "  image:"),
        None,
    )
    if image_start is None:
        raise ValueError(f"{path}: {component} 缺少 image 块")

    image_end = end
    for index in range(image_start + 1, end):
        if re.match(r"^  \S", lines[index]):
            image_end = index
            break

    tag_index = next(
        (index for index in range(image_start + 1, image_end) if re.match(r"^    tag:\s*", lines[index])),
        None,
    )
    if tag_index is None:
        raise ValueError(f"{path}: {component}.image 缺少 tag")

    newline = "\n" if lines[tag_index].endswith("\n") else ""
    replacement = f'    tag: "{tag}"{newline}'
    if lines[tag_index] == replacement:
        return False
    lines[tag_index] = replacement
    path.write_text("".join(lines), encoding="utf-8")
    return True


def main() -> None:
    parser = argparse.ArgumentParser(description="更新环境仓 WeKnora 非生产镜像 tag")
    parser.add_argument("--tag", required=True)
    parser.add_argument("--file", action="append", required=True, type=Path)
    args = parser.parse_args()

    changed = False
    for values_file in args.file:
        for component in ("frontend", "app", "supportAuth"):
            changed = update_image_tag(values_file, component, args.tag) or changed
        print(f"{values_file}: tag={args.tag}")
    print(f"changed={str(changed).lower()}")


if __name__ == "__main__":
    main()
