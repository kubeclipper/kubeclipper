"""Read the same strict acceptance record for run selection and release gating."""
import re
import sys

import yaml


STRING = "tag:yaml.org,2002:str"
INTEGER = "tag:yaml.org,2002:int"
REQUIRED = {
    "candidate_sha": (STRING, r"[0-9a-f]{40}"),
    "result": (STRING, r"passed"),
    "qualification_run_id": (INTEGER, r"[1-9][0-9]*"),
    "qualification_run_attempt": (INTEGER, r"[1-9][0-9]*"),
    "release_manifest_sha256": (STRING, r"[0-9a-f]{64}"),
    "release_proof_sha256": (STRING, r"[0-9a-f]{64}"),
}
OPTIONAL = {
    "release_tag": (STRING, r"v[0-9]+\.[0-9]+\.[0-9]+"),
    "round": (STRING, None),
    "notes": (STRING, None),
}


class RecordLoader(yaml.SafeLoader):
    def compose_node(self, parent, index):
        event = self.peek_event()
        if isinstance(event, yaml.events.NodeEvent) and event.anchor is not None:
            raise ValueError("acceptance record cannot use anchors or aliases")
        return super().compose_node(parent, index)


def read_record(path, sha, tag):
    with open(path, encoding="utf-8") as stream:
        node = yaml.compose(stream, Loader=RecordLoader)
    if not isinstance(node, yaml.MappingNode) or node.tag != "tag:yaml.org,2002:map":
        raise ValueError("acceptance record must be one YAML mapping")
    fields = REQUIRED | OPTIONAL
    values = {}
    for key, value in node.value:
        if not isinstance(key, yaml.ScalarNode) or key.tag != STRING or key.value not in fields:
            raise ValueError("acceptance record contains an unsupported key")
        name = key.value
        if name in values:
            raise ValueError(f"acceptance record contains duplicate {name}")
        expected_tag, pattern = fields[name]
        if (not isinstance(value, yaml.ScalarNode) or value.tag != expected_tag
                or (pattern is not None and not re.fullmatch(pattern, value.value))):
            raise ValueError(f"acceptance record has an invalid {name}")
        values[name] = value.value
    missing = REQUIRED.keys() - values.keys()
    if missing:
        raise ValueError("acceptance record is missing " + ", ".join(sorted(missing)))
    if values["candidate_sha"] != sha or values.get("release_tag", tag) != tag:
        raise ValueError("acceptance record does not match candidate SHA and release tag")
    return values


if __name__ == "__main__":
    try:
        record = read_record(*sys.argv[1:])
    except (OSError, ValueError, yaml.YAMLError) as exc:
        sys.exit(f"RELEASE GATE BLOCKED: {exc}")
    print(record["qualification_run_id"], record["qualification_run_attempt"],
          record["release_manifest_sha256"], record["release_proof_sha256"])
