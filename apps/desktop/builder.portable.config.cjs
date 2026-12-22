const base = require("./builder.config.cjs");

// 生成单文件便携版 exe（双击自解压到临时目录运行），输出到独立目录。
module.exports = {
  ...base,
  electronDist: require("path").join(__dirname, "../../../../tools/electron-dist"),
  directories: { output: "../../release-portable" },
  compression: "normal",
  win: {
    ...base.win,
    target: ["portable"],
    artifactName: "NeoRead-Portable-${version}-win-${arch}.${ext}",
  },
  portable: {
    artifactName: "NeoRead-Portable-${version}-win-${arch}.${ext}",
  },
};
