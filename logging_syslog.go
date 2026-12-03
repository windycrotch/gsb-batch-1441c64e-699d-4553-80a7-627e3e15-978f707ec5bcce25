//go:build !windows

/*
 * VC5 load balancer. Copyright (C) 2021-present David Coles
 *
 * This program is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License along
 * with this program; if not, write to the Free Software Foundation, Inc.,
 * 51 Franklin Street, Fifth Floor, Boston, MA 02110-1301 USA.
 */

package vc5

import "log/syslog"

func syslogSink() chan ent {

	s, err := syslog.New(syslog.LOG_WARNING|syslog.LOG_DAEMON, "")

	if err != nil {
		return nil
	}

	c := make(chan ent, 1000)

	go func() {
		for e := range c {
			switch e.level {
			case EMERG:
				err = s.Emerg(e.text)
			case ALERT:
				err = s.Alert(e.text)
			case CRIT:
				err = s.Crit(e.text)
			case ERR:
				err = s.Err(e.text)
			case WARNING:
				err = s.Warning(e.text)
			case NOTICE:
				err = s.Notice(e.text)
			case INFO:
				err = s.Info(e.text)
			case DEBUG:
				err = s.Debug(e.text)
			}
		}
	}()

	return c
}
