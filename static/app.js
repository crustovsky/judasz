import {VideoRTC} from './live/video-rtc.js';

const $ = id => document.getElementById(id);

// Video. go2rtc's player element does the work; this adds status reporting.

function banner(text, bad) {
	$('banner').textContent = text;
	$('banner').classList.toggle('bad', !!bad);
}

class JudaszVideo extends VideoRTC {
	constructor() {
		super();
		this.mode = 'mse';
	}

	oninit() {
		super.oninit();
		this.video.controls = false;
		this.video.muted = true; // browsers only autoplay muted video
		this.video.addEventListener('playing', () => {
			this.failed = false;
			banner('');
		});
	}

	onconnect() {
		const started = super.onconnect();
		if (started && !this.failed) banner('Connecting');
		return started;
	}

	onopen() {
		const modes = super.onopen();
		this.onmessage['judasz'] = msg => {
			if (msg.type === 'error') this.fail('No video from the camera: ' + msg.value);
		};
		return modes;
	}

	onclose() {
		const reconnecting = super.onclose();
		if (reconnecting && !this.failed) banner('Stream lost. Reconnecting', true);
		return reconnecting;
	}

	// fail shows the problem and drops the connection. The base class then
	// reconnects on its own schedule. The message stays until video plays.
	fail(text) {
		this.failed = true;
		banner(text + '. Retrying', true);
		if (this.ws) this.ws.close();
	}
}
customElements.define('judasz-video', JudaszVideo);

const player = $('video');
let quality = localStorage.getItem('quality') === 'cam_sub' ? 'cam_sub' : 'cam';

function play() {
	player.failed = false;
	player.ondisconnect();
	player.src = new URL('live/api/ws?src=' + quality, location.href);
	$('quality').textContent = quality === 'cam' ? 'HD' : 'SD';
}
play();

// The socket can stay open while the picture freezes. Notice that too.
let lastTime = -1, frozenFor = 0;
setInterval(() => {
	const v = player.video;
	if (document.hidden || !v || player.wsState !== WebSocket.OPEN) return frozenFor = 0;
	frozenFor = v.currentTime === lastTime ? frozenFor + 1 : 0;
	lastTime = v.currentTime;
	if (frozenFor >= 3) {
		frozenFor = 0;
		player.fail('Video has stopped');
	}
}, 4000);

$('sound').onclick = () => {
	const v = player.video;
	v.muted = !v.muted;
	$('sound').textContent = v.muted ? 'Sound off' : 'Sound on';
	$('sound').setAttribute('aria-pressed', !v.muted);
};

$('quality').onclick = () => {
	quality = quality === 'cam' ? 'cam_sub' : 'cam';
	localStorage.setItem('quality', quality);
	play();
};

$('fullscreen').onclick = () => {
	if (document.fullscreenElement) document.exitFullscreen();
	else if ($('stage').requestFullscreen) $('stage').requestFullscreen();
	else if (player.video.webkitEnterFullscreen) player.video.webkitEnterFullscreen(); // iPhone
};

// Pan, tilt, zoom. While a button is held the request repeats; the server
// stops the camera on release, or by itself when the repeats stop coming.

// The notice shows a failed command for a few seconds, otherwise the
// camera's health.
let cameraError = '', flashUntil = 0;

function notice(text) {
	$('notice').textContent = text;
	$('notice').hidden = !text;
}

function flash(text) {
	flashUntil = Date.now() + 4000;
	notice(text);
	setTimeout(() => Date.now() >= flashUntil && notice(cameraError), 4100);
}

function send(op, press) {
	return fetch('api/ptz', {method: 'POST', body: new URLSearchParams({op, press}), keepalive: true});
}

let held = null; // {op, press}

async function hold(op) {
	if (held) return;
	const mine = held = {op, press: Date.now() + '-' + Math.random()};
	for (const b of document.querySelectorAll('[data-op]')) b.classList.toggle('held', b.dataset.op === op);
	while (held === mine) {
		const started = Date.now();
		try {
			const res = await send(op, mine.press);
			if (!res.ok) throw new Error(await res.text());
		} catch (err) {
			if (held === mine) {
				flash('Camera did not move: ' + err.message.trim());
				release();
			}
			return;
		}
		await new Promise(done => setTimeout(done, Math.max(0, 150 - (Date.now() - started))));
	}
}

function release() {
	if (!held) return;
	const {press} = held;
	held = null;
	for (const b of document.querySelectorAll('.held')) b.classList.remove('held');
	send('Stop', press).catch(() => {}); // the server stops by itself if this is lost
}

for (const b of document.querySelectorAll('[data-op]')) {
	b.addEventListener('pointerdown', ev => {
		if (ev.button !== 0) return;
		b.setPointerCapture(ev.pointerId);
		hold(b.dataset.op);
	});
	for (const type of ['pointerup', 'pointercancel', 'lostpointercapture']) b.addEventListener(type, release);
	b.addEventListener('contextmenu', ev => ev.preventDefault());
}

const keys = {ArrowUp: 'Up', ArrowDown: 'Down', ArrowLeft: 'Left', ArrowRight: 'Right', '+': 'ZoomInc', '=': 'ZoomInc', '-': 'ZoomDec'};
let heldKey = null;
addEventListener('keydown', ev => {
	const op = keys[ev.key];
	if (!op || ev.ctrlKey || ev.metaKey || ev.altKey || $('viewer').open) return;
	ev.preventDefault();
	if (ev.repeat || held) return;
	heldKey = ev.key;
	hold(op);
});
addEventListener('keyup', ev => {
	if (ev.key === heldKey) {
		heldKey = null;
		release();
	}
});
addEventListener('blur', release);
addEventListener('pagehide', release);
document.addEventListener('visibilitychange', () => document.hidden && release());

// Motion snapshots and camera health.

let shown = '';

async function refresh() {
	if (document.hidden) return;
	let state;
	try {
		state = await (await fetch('api/state')).json();
		cameraError = state.cameraError ? 'Camera is not answering: ' + state.cameraError : '';
	} catch {
		cameraError = 'Judasz is not answering';
	}
	if (Date.now() >= flashUntil) notice(cameraError);
	if (!state) return;
	$('quality').hidden = !state.sub;

	const ids = state.events.map(e => e.id).join();
	if (ids === shown) return;
	shown = ids;
	$('empty').hidden = state.events.length > 0;
	$('strip').replaceChildren(...state.events.map(e => {
		const li = document.createElement('li');
		const button = document.createElement('button');
		const img = document.createElement('img');
		const time = document.createElement('span');
		const when = new Date(e.time * 1000);
		const today = when.toDateString() === new Date().toDateString();
		img.src = 'api/snap/' + e.id + '?thumb';
		img.loading = 'lazy';
		img.alt = '';
		time.textContent = (today ? '' : when.toLocaleDateString([], {day: 'numeric', month: 'short'}) + ' ') +
			when.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'});
		button.onclick = () => {
			$('viewer').querySelector('img').src = 'api/snap/' + e.id;
			$('viewer').showModal();
		};
		button.append(img, time);
		li.append(button);
		return li;
	}));
}
refresh();
setInterval(refresh, 5000);
document.addEventListener('visibilitychange', refresh);
