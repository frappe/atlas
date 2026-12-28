/* global Terminal */

// Metal reads at most 32 KiB in one message, so a large paste goes out in parts.
const MAXIMUM_INPUT_BYTES = 16 * 1024;

const container = document.getElementById("console");
const encoder = new TextEncoder();

// The ticket is in the URL fragment, so it never reaches a server log or a Referer.
const ticket = location.hash.slice(1);
history.replaceState(null, "", "/");

const terminal = new Terminal({ cursorBlink: true, fontFamily: "monospace", fontSize: 13 });
terminal.open(container);
fitTerminal();
terminal.focus();

// Console history can hold cursor queries. A reply to a replayed query would reach the shell as typed input.
const replayedQueries = terminal.parser.registerCsiHandler({ final: "n" }, () => true);
const firstKey = terminal.onKey(() => {
	replayedQueries.dispose();
	firstKey.dispose();
});

const socket = new WebSocket(`wss://${location.host}/console`);
socket.binaryType = "arraybuffer";
socket.onopen = () => {
	socket.send(ticket);
	sendSize();
};
socket.onmessage = (event) => terminal.write(new Uint8Array(event.data));
// The ticket works once, so this page cannot connect again.
socket.onclose = (event) => {
	const ended = document.getElementById("ended");
	ended.textContent = event.reason || "Console disconnected";
	ended.hidden = false;
};

terminal.onData((text) => {
	const data = encoder.encode(text);
	for (let start = 0; start < data.length; start += MAXIMUM_INPUT_BYTES) {
		send(data.subarray(start, start + MAXIMUM_INPUT_BYTES));
	}
});
terminal.onResize(sendSize);
addEventListener("resize", fitTerminal);
container.addEventListener("mouseup", copySelection);

function send(message) {
	if (socket.readyState === WebSocket.OPEN) socket.send(message);
}

function sendSize() {
	send(JSON.stringify({ resize: { cols: terminal.cols, rows: terminal.rows } }));
}

function fitTerminal() {
	const screen = container.querySelector(".xterm-screen");
	// The viewport is as wide as the container without the scroll bar.
	const viewport = container.querySelector(".xterm-viewport");
	const columns = Math.floor((viewport.clientWidth * terminal.cols) / screen.offsetWidth);
	const rows = Math.floor((viewport.clientHeight * terminal.rows) / screen.offsetHeight);
	if (columns > 1 && rows > 0) terminal.resize(columns, rows);
}

let copiedTimer;
async function copySelection() {
	if (!terminal.hasSelection()) return;
	await navigator.clipboard.writeText(terminal.getSelection());

	const copied = document.getElementById("copied");
	copied.classList.add("visible");
	clearTimeout(copiedTimer);
	copiedTimer = setTimeout(() => copied.classList.remove("visible"), 1200);
}
