// 5초마다 같은 화면을 다시 받아 <main> 의 달라진 부분만 교체. 노드를 유지해 포커스와 스크롤 보존.
"use strict";
(() => {
	const interval = 5000;
	const stale = document.getElementById("stale");
	const main = document.querySelector("main");

	const busy = () => document.hidden || !getSelection().isCollapsed;

	// 목록의 행은 data-key 로, 나머지는 순서로 대응.
	const morph = (from, to) => {
		if (from.nodeType !== Node.ELEMENT_NODE) {
			if (from.nodeValue !== to.nodeValue) from.nodeValue = to.nodeValue;
			return;
		}
		for (const { name } of [...from.attributes]) {
			if (!to.hasAttribute(name)) from.removeAttribute(name);
		}
		for (const { name, value } of to.attributes) {
			if (from.getAttribute(name) !== value) from.setAttribute(name, value);
		}
		const keyed = new Map();
		for (const child of from.children) {
			if (child.dataset.key) keyed.set(child.dataset.key, child);
		}
		[...to.childNodes].forEach((next, i) => {
			const key = next.dataset?.key;
			let current = from.childNodes[i];
			if (key) current = keyed.get(key);
			if (current && current.nodeName === next.nodeName && current.dataset?.key === key) {
				if (current !== from.childNodes[i]) from.insertBefore(current, from.childNodes[i] ?? null);
				morph(current, next);
			} else {
				from.insertBefore(document.importNode(next, true), from.childNodes[i] ?? null);
			}
		});
		while (from.childNodes.length > to.childNodes.length) from.lastChild.remove();
	};

	const refresh = async () => {
		if (!main.hasAttribute("data-refresh")) return;
		if (!busy()) {
			try {
				const response = await fetch(location.href, { signal: AbortSignal.timeout(10000) });
				if (new URL(response.url).pathname === "/login") {
					location.assign("/login");
					return;
				}
				if (!response.ok) throw new Error(response.status);
				const page = new DOMParser().parseFromString(await response.text(), "text/html");
				stale.hidden = true;
				// 받는 사이에 선택을 시작했을 가능성.
				if (!busy()) {
					const focused = document.activeElement;
					morph(main, page.querySelector("main"));
					if (focused?.isConnected && focused !== document.activeElement) focused.focus({ preventScroll: true });
				}
			} catch {
				stale.hidden = false;
			}
		}
		setTimeout(refresh, interval);
	};

	setTimeout(refresh, interval);
})();
