# Quipped

Keeps the last few minutes of your screen and sound in memory. Press a hotkey to save them as an MP4.

- **Alt+F10** saves a clip to `Videos\Quipped`.
- Open the app, or click its tray icon, for the controls, settings and clip editor.
- Recordings go to the **Recordings** folder and trimmed clips to the **Output** folder. Trimming leaves the original alone.
- Drag more clips from the list onto the three tracks to combine them. Each piece can be moved, trimmed, split, faded and made see-through. Where pieces overlap, the bottom track shows in front and all of their sound plays. An unfinished edit is kept until you open a clip on its own.
- The window is a page (`editor.html`) served only to this PC and shown by Microsoft Edge.
- With **Minimize to system tray** on, minimizing or closing the window keeps recording in the tray. To quit, right-click the tray icon. With it off, closing the window quits.
- Settings are stored in `%APPDATA%\Quipped\settings.json`. Edits there apply when you save the file.

## Settings worth knowing

| Setting | Meaning |
|---|---|
| `hotkey` | e.g. `Alt+F10`, `Ctrl+Shift+S` |
| `bufferSeconds` | 5 to 1200 |
| `fps`, `bitrateMbps` | Quality. Memory use is roughly `bitrateMbps / 8 * bufferSeconds` MB |
| `monitor` | 0 is the first display, 1 the second |
| `splitAudio` | Also keeps each app and the microphone on its own track, for the volume sliders. Anything too quiet to hear in the clip gets no track |
| `audioOffsetMs` | Positive plays audio later, if sync is ever off |

## Updates

A copy without a `source` folder next to it checks this project's GitHub releases when it starts and every six hours. If there's a different `Quipped.exe`, the window offers it. It's downloaded only when you press **Update Quipped**, and used only if it matches the SHA-256 GitHub lists. Nothing else is sent or fetched.

To post a new version, make a GitHub release and attach the app as `Quipped.exe`.

## Building from source

Press **Update Quipped** in the app. `Update.bat` does the same if the app won't open. Or install Go 1.21 or newer and run:

    go build -trimpath -ldflags "-H windowsgui -s -w" -o Quipped.exe .

No third-party Go packages are used. FFmpeg 6.0 or newer is needed at run time.

`rsrc_windows_amd64.syso` holds the app icon and manifest. To rebuild it: `windres -F pe-x86-64 app.rc rsrc_windows_amd64.syso`.
