const base = require("./builder.config.cjs");

// 生成 NSIS 安装包（NeoRead-Setup），输出到独立目录，避免与已占用产物冲突。
module.exports = {
  ...base,
  electronDist: require("path").join(__dirname, "../../../../tools/electron-dist"),
  directories: { output: "../../release-installer" },
  win: {
    ...base.win,
    target: ["nsis"],
    artifactName: "NeoRead-Setup-${version}-win-${arch}.${ext}",
  },
};
