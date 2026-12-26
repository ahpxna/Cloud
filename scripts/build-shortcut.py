#!/usr/bin/env python3
"""Build and sign the "Family Cloud" iOS shortcut (macOS only).

The shortcut holds no address and no key. The web app runs it once with
"ket-noi https://<host> fpcu_<key>"; it keeps that in a file on the phone
and reads it from then on. One signed file therefore serves the whole
family, and nobody has to paste anything.

    scripts/build-shortcut.py out.shortcut              # sign for sharing
    scripts/build-shortcut.py --unsigned out.shortcut   # inspect the plist
"""

import argparse
import pathlib
import plistlib
import subprocess
import sys
import tempfile
import uuid

# Plain letters only: macOS stores accents in decomposed form, and then the web
# app's shortcuts:// link no longer finds the shortcut by name.
NAME = "Family Cloud"
SETTINGS_FILE = "family-cloud.txt"
CONNECT = "ket-noi"
# "On My iPhone": the Shortcuts folder needs iCloud Drive, which may be off.
ON_THIS_PHONE = {
    "displayName": "On My iPhone",
    "filename": "File Provider Storage",
    "fileLocation": {"WFFileLocationType": "LocalStorage", "relativeSubpath": ""},
}
PLACEHOLDER = "\ufffc"
INPUT = {"Type": "ExtensionInput"}
REPEAT_ITEM = {"Type": "Variable", "VariableName": "Repeat Item"}
IS, HAS_VALUE = 4, 100


def variable(name):
    return {"Type": "Variable", "VariableName": name}


def attachment(value):
    return {"Value": value, "WFSerializationType": "WFTextTokenAttachment"}


def text(*parts):
    """A text field; every part is literal text or a variable."""
    string, ranges = "", {}
    for part in parts:
        if isinstance(part, str):
            string += part
        else:
            ranges["{%d, 1}" % (len(string.encode("utf-16-le")) // 2)] = part
            string += PLACEHOLDER
    value = {"string": string}
    if ranges:
        value["attachmentsByRange"] = ranges
    return {"Value": value, "WFSerializationType": "WFTextTokenString"}


def dictionary(**fields):
    items = [
        {"WFItemType": 0, "WFKey": text(key), "WFValue": text(*value)}
        for key, value in ((key.replace("_", "-"), value) for key, value in fields.items())
    ]
    return {"Value": {"WFDictionaryFieldValueItems": items}, "WFSerializationType": "WFDictionaryFieldValue"}


class Workflow:
    def __init__(self):
        self.actions = []

    def identifier(self):
        return str(uuid.uuid5(uuid.NAMESPACE_URL, "family-photo-cloud/%d" % len(self.actions))).upper()

    def add(self, action, output=None, **parameters):
        """Append an action; with output, return its result as a variable."""
        identifier = self.identifier()
        self.actions.append({
            "WFWorkflowActionIdentifier": "is.workflow.actions." + action,
            "WFWorkflowActionParameters": {"UUID": identifier, **parameters},
        })
        if output:
            return {"Type": "ActionOutput", "OutputUUID": identifier, "OutputName": output}
        return None

    def block(self, action, mode, group, **parameters):
        self.actions.append({
            "WFWorkflowActionIdentifier": "is.workflow.actions." + action,
            "WFWorkflowActionParameters": {"GroupingIdentifier": group, "WFControlFlowMode": mode, **parameters},
        })

    def when(self, value, then, otherwise=None, condition=HAS_VALUE, equals=None):
        group = self.identifier()
        extra = {} if equals is None else {"WFConditionalActionString": equals}
        self.block("conditional", 0, group, WFCondition=condition,
                   WFInput={"Type": "Variable", "Variable": attachment(value)}, **extra)
        then()
        if otherwise:
            self.block("conditional", 1, group)
            otherwise()
        self.block("conditional", 2, group)

    def menu(self, prompt, choices):
        group = self.identifier()
        self.block("choosefrommenu", 0, group, WFMenuPrompt=prompt, WFMenuItems=list(choices))
        for title, run in choices.items():
            self.block("choosefrommenu", 1, group, WFMenuItemTitle=title)
            run()
        self.block("choosefrommenu", 2, group)

    def each(self, value, run):
        group = self.identifier()
        self.block("repeat.each", 0, group, WFInput=attachment(value))
        run()
        self.block("repeat.each", 2, group)

    def match(self, value, pattern):
        return self.add("text.match", "Matches", text=text(value), WFMatchTextPattern=pattern)

    def field(self, value, key):
        return self.add("getvalueforkey", "Dictionary Value", WFInput=attachment(value), WFDictionaryKey=key)


def build():
    flow = Workflow()
    photos, sent, failed = variable("Ảnh"), variable("Đã gửi"), variable("Chưa gửi")

    def remember():
        given = flow.add("gettext", "Text", WFTextActionText=text(INPUT))
        flow.add("documentpicker.save", WFInput=attachment(given), WFAskWhereToSave=False, WFFolder=ON_THIS_PHONE,
                 WFFileDestinationPath=SETTINGS_FILE, WFSaveFileOverwrite=True)

    name = flow.add("getitemname", "Name", WFInput=attachment(INPUT))
    connecting = flow.match(name, "^" + CONNECT)
    flow.when(connecting, remember)
    setup = flow.add("documentpicker.open", "File", WFShowFilePicker=False, WFFile=ON_THIS_PHONE, WFGetFilePath=SETTINGS_FILE,
                     WFFileErrorIfNotFound=False, SelectMultiple=False)
    server = flow.match(setup, r"https?://[^\s/]+")
    key = flow.match(setup, r"fpcu_[A-Za-z0-9_-]+")
    upload_url, bearer = text(server, "/v1/direct-uploads"), ["Bearer ", key]

    def alert(title, *message):
        flow.add("alert", WFAlertActionTitle=title, WFAlertActionMessage=text(*message),
                 WFAlertActionCancelButtonShown=False)

    def check_connection():
        # An empty request with a valid key is refused for its missing hash;
        # any other answer means the key or address is wrong.
        answer = flow.add(
            "downloadurl", "Contents of URL", WFURL=upload_url, WFHTTPMethod="POST", ShowHeaders=True,
            WFHTTPHeaders=dictionary(Authorization=bearer), WFHTTPBodyType="JSON", WFJSONValues=dictionary(check=["1"]))
        flow.when(flow.match(answer, "invalid_sha256"), lambda: None,
                  otherwise=lambda: alert("Chưa kết nối được", "Mở kho ảnh → Cài đặt → Cài phím tắt để làm lại."))

    def send_one():
        digest = flow.add("hash", "Hash", WFInput=attachment(REPEAT_ITEM), WFHashType="SHA256")
        name = flow.add("getitemname", "Name", WFInput=attachment(REPEAT_ITEM))
        encoded = flow.add("urlencode", "URL Encoded Text", WFInput=text(name))
        answer = flow.add(
            "downloadurl", "Contents of URL", WFURL=upload_url, WFHTTPMethod="POST", ShowHeaders=True,
            WFHTTPHeaders=dictionary(Authorization=bearer, X_Content_SHA256=[digest], X_File_Name=[encoded]),
            WFHTTPBodyType="File", WFRequestVariable=attachment(REPEAT_ITEM))
        accepted = flow.match(flow.field(answer, "state"), "^(received|verifying|verified|committing|available)$")
        flow.when(accepted,
                  lambda: flow.add("appendvariable", WFInput=attachment(accepted), WFVariableName="Đã gửi"),
                  lambda: flow.add("appendvariable", WFInput=attachment(encoded), WFVariableName="Chưa gửi"))

    def report_failures():
        count = flow.add("count", "Count", Input=attachment(failed), WFCountType="Items")
        alert("Còn ảnh chưa gửi được", count, " mục chưa lên kho ảnh. Kiểm tra Tailscale đang bật rồi gửi lại. "
              "Nếu vẫn lỗi: Cài đặt → Cài phím tắt.")

    def report_success():
        count = flow.add("count", "Count", Input=attachment(sent), WFCountType="Items")
        flow.add("notification", WFNotificationActionTitle=NAME,
                 WFNotificationActionBody=text("Đã gửi ", count, " mục lên kho ảnh."))

    def send_all():
        flow.each(photos, send_one)
        flow.when(failed, report_failures, lambda: flow.when(sent, report_success))

    def send_shared():
        flow.add("setvariable", WFInput=attachment(INPUT), WFVariableName="Ảnh")
        send_all()

    def send_picked():
        picked = flow.add("selectphoto", "Photos", WFSelectMultiplePhotos=True)
        flow.add("setvariable", WFInput=attachment(picked), WFVariableName="Ảnh")
        send_all()

    def open_page(page):
        return lambda: flow.add("openurl", WFInput=text(server, "/app/#" + page))

    def with_input():
        flow.when(connecting, check_connection, send_shared)

    def without_input():
        flow.menu(NAME, {
            "Gửi ảnh lên": send_picked,
            "Xem ảnh": open_page("library"),
            "Tiến trình tải lên": open_page("uploads"),
        })

    flow.when(key, lambda: flow.when(INPUT, with_input, without_input),
              lambda: alert("Phím tắt chưa có mã", "Mở kho ảnh → Cài đặt → Cài phím tắt để làm lại."))
    # Without this iOS asks whether the last result may be passed on.
    flow.add("nothing")

    return {
        "WFWorkflowActions": flow.actions,
        "WFWorkflowClientVersion": "4610.1",
        "WFWorkflowHasOutputFallback": False,
        "WFWorkflowHasShortcutInputVariables": True,
        "WFWorkflowIcon": {"WFWorkflowIconGlyphNumber": 61440, "WFWorkflowIconStartColor": 1440408063},
        "WFWorkflowImportQuestions": [],
        # Text is accepted for the connection that the web app starts.
        "WFWorkflowInputContentItemClasses": ["WFImageContentItem", "WFAVAssetContentItem", "WFStringContentItem"],
        "WFWorkflowMinimumClientVersion": 900,
        "WFWorkflowMinimumClientVersionString": "900",
        "WFWorkflowOutputContentItemClasses": [],
        "WFWorkflowTypes": ["ActionExtension", "WFWorkflowTypeShowInSearch"],
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("output", type=pathlib.Path)
    parser.add_argument("--unsigned", action="store_true", help="write the plain plist, which iOS will not import")
    options = parser.parse_args()
    contents = plistlib.dumps(build(), fmt=plistlib.FMT_BINARY)
    if options.unsigned:
        options.output.write_bytes(contents)
        return 0
    with tempfile.TemporaryDirectory() as directory:
        plain = pathlib.Path(directory) / "plain.shortcut"
        plain.write_bytes(contents)
        return subprocess.run(
            ["shortcuts", "sign", "--mode", "anyone", "--input", str(plain), "--output", str(options.output)],
            check=False,
        ).returncode


if __name__ == "__main__":
    sys.exit(main())
