/**
 * encAV1remote.js - EPGStation AV1 encode script that delegates to remote-enc.
 *
 * Builds the same ffmpeg arguments as enc265l.js, writes them to a job.json,
 * and spawns the remote-enc command (Go). remote-enc uploads the TS to OCI
 * Object Storage, launches a preemptible instance, runs ffmpeg there, streams
 * progress back, downloads the result, and terminates the instance. On any
 * infrastructure failure it falls back to a local ffmpeg encode internally,
 * so this script only forwards progress JSON and the exit code.
 *
 * Environment:
 *   INPUT / OUTPUT / AUDIOCOMPONENTTYPE / FFPROBE - provided by EPGStation
 *   REMOTE_ENC_BIN    - path to remote-enc (default /usr/local/bin/remote-enc)
 *   REMOTE_ENC_CONFIG - path to remote-enc config (default /app/config/remote-enc/config.json)
 */
const spawn = require('child_process').spawn;
const execFile = require('child_process').execFile;
const fs = require('fs');
const os = require('os');
const path = require('path');

const ffprobe = process.env.FFPROBE;
const remoteEnc = process.env.REMOTE_ENC_BIN || '/usr/local/bin/remote-enc';
const remoteEncConfig = process.env.REMOTE_ENC_CONFIG || '/app/config/remote-enc/config.json';

const input = process.env.INPUT;
const output = process.env.OUTPUT;
const isDualMono = parseInt(process.env.AUDIOCOMPONENTTYPE, 10) == 2;

// Quality variants via argv, e.g. enc265remote.js crf=32 preset=5 height=720
// local=1 skips OCI and encodes on this machine (remote-enc -local-only),
// keeping the same progress JSON, subtitles and dual-mono handling.
// SVT-AV1 preset is numeric 0-13 (lower = slower/better). Defaults: crf 35 / preset 6 / source height.
const opts = { crf: '35', preset: '6', height: '', local: '' };
for (const a of process.argv.slice(2)) {
    const m = a.match(/^(crf|preset|height|local)=(.+)$/);
    if (m) opts[m[1]] = m[2];
}

// {INPUT}/{OUTPUT} are substituted by remote-enc (remote paths) or by its
// local fallback (real paths). Argument set mirrors enc265l.js.
const args = ['-y'];
// 字幕用
args.push('-fix_sub_duration');
// input 設定
args.push('-i', '{INPUT}');
// ビデオストリーム設定
args.push('-map', '0:v', '-c:v', 'libsvtav1');
// インターレス解除 + アスペクト比修正 (1440x1080 SAR4:3 -> 1920x1080 SAR1:1)
let vf = 'yadif,scale=trunc(iw*sar/2)*2:ih:flags=lanczos,setsar=1';
if (opts.height !== '') {
    vf += `,scale=-2:${opts.height}:flags=lanczos`;
}
args.push('-vf', vf);
// オーディオストリーム設定
if (isDualMono) {
    args.push(
        '-filter_complex',
        'channelsplit[FL][FR]',
        '-map', '[FL]',
        '-map', '[FR]',
        '-metadata:s:a:0', 'language=jpn',
        '-metadata:s:a:1', 'language=eng',
        '-ac', '1',
    );
} else {
    args.push('-map', '0:a');
}
args.push('-c:a', 'aac');
args.push('-b:a', '64k');
// 字幕ストリーム設定
args.push('-map', '0:s?', '-c:s', 'mov_text');
// 品質設定
args.push('-preset', opts.preset, '-crf', opts.crf);
// NOTE: enc265l.js passes '-threads 3', but that does not limit libx265's
// thread pools (verified 2026-12-11: identical fps/output with and without).
// It is omitted here so the remote instance can use all cores.
// 出力ファイル
args.push('{OUTPUT}');

/**
 * 動画長取得関数
 * @param {string} filePath ファイルパス
 * @return number 動画長を返す (秒)
 */
const getDuration = filePath => {
    return new Promise((resolve, reject) => {
        execFile(ffprobe, ['-v', '0', '-show_format', '-of', 'json', filePath], (err, stdout) => {
            if (err) {
                reject(err);
                return;
            }
            try {
                const result = JSON.parse(stdout);
                resolve(parseFloat(result.format.duration));
            } catch (err) {
                reject(err);
            }
        });
    });
};

(async () => {
    const duration = await getDuration(input);

    const jobPath = path.join(os.tmpdir(), `remote-enc-job-${process.pid}.json`);
    fs.writeFileSync(jobPath, JSON.stringify({ duration_sec: duration, ffmpeg_args: args }));

    const encArgs = ['-config', remoteEncConfig, '-job', jobPath];
    if (opts.local === '1') {
        encArgs.push('-local-only');
    }
    const child = spawn(remoteEnc, encArgs, {
        env: { ...process.env, INPUT: input, OUTPUT: output },
    });

    // remote-enc already emits EPGStation progress JSON on stdout; forward as-is.
    let stdoutBuf = '';
    child.stdout.on('data', data => {
        stdoutBuf += String(data);
        const lines = stdoutBuf.split('\n');
        stdoutBuf = lines.pop();
        for (const line of lines) {
            if (line.trim() !== '') {
                console.log(line);
            }
        }
    });

    child.stderr.on('data', data => {
        console.error(String(data).trimEnd());
    });

    child.on('error', err => {
        console.error(err);
        try { fs.unlinkSync(jobPath); } catch (e) { /* ignore */ }
        process.exitCode = 1;
    });

    child.on('close', code => {
        try { fs.unlinkSync(jobPath); } catch (e) { /* ignore */ }
        process.exitCode = code;
    });

    process.on('SIGINT', () => {
        child.kill('SIGINT');
    });
})();
