# Ada

Run a coding task from the command line or continue a saved session.

## Build

Use Go 1.26 and Git.

```sh
make build
make test
make smoke
```

## Usage

Set `DEEPSEEK_API_KEY` or select a configured model with `-m provider/model`.

```sh
./build/ada
./build/ada -p "Summarize the changes" --read-only
./build/ada --prompt-file - --output-format json < prompt.txt
./build/ada sessions
./build/ada -c
```

[MIT](LICENSE)
